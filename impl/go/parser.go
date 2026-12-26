package jed

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// foldInt converts a lexed unsigned magnitude (<= 2^63) and a sign into a signed
// i64, reporting ok=false when the result does not fit (a bare 2^63, or the
// not-negated 2^63). -(2^63) folds to i64's minimum. See spec/design/grammar.md §4.
func foldInt(magnitude uint64, negate bool) (int64, bool) {
	if negate {
		if magnitude <= uint64(math.MaxInt64) {
			return -int64(magnitude), true
		}
		if magnitude == uint64(1)<<63 {
			return math.MinInt64, true
		}
		return 0, false
	}
	if magnitude <= uint64(math.MaxInt64) {
		return int64(magnitude), true
	}
	return 0, false
}

// intLiteral is the literal of a lexed integer magnitude (<= 2^63) and a sign: an integer, or
// PostgreSQL's numeric constant when it fits no i64 (a bare 2^63) — types.md §6.
func intLiteral(magnitude uint64, negate bool) literal {
	if v, ok := foldInt(magnitude, negate); ok {
		return literal{Kind: literalInt, Int: v}
	}
	return literal{Kind: literalDecimal, Dec: decimalFromDigitsScale(negate, strconv.FormatUint(magnitude, 10), 0)}
}

// negateLiteral is the literal -lit for a numeric literal (PostgreSQL's doNegate, which folds a
// minus over a constant at any depth: `- -5`, `-(-2147483648)`): -(i64's minimum) is the numeric
// 2^63. ok=false for any other literal.
func negateLiteral(lit *literal) (literal, bool) {
	switch lit.Kind {
	case literalInt:
		if lit.Int == math.MinInt64 {
			return literal{Kind: literalDecimal, Dec: decimalFromDigitsScale(false, "9223372036854775808", 0)}, true
		}
		return literal{Kind: literalInt, Int: -lit.Int}, true
	case literalDecimal:
		return literal{Kind: literalDecimal, Dec: lit.Dec.negate()}, true
	}
	return literal{}, false
}

// binaryExpr builds a binary-operator expression node; pos is the operator's character position
// (spec/design/error-fields.md §10.2).
func newBinaryExpr(op binaryOp, lhs, rhs exprNode, pos srcPos) exprNode {
	return exprNode{Kind: exprBinary, Binary: &binaryExpr{Op: op, Lhs: lhs, Rhs: rhs}, Pos: pos}
}

// Hand-written recursive-descent parser (CLAUDE.md §5, §10).
//
// Statement productions are filled in feature-by-feature (Phases B–E). Until a
// production is implemented it returns a structured 0A000 feature-not-supported
// error rather than panicking, so the harness reports "not yet" cleanly.

// Parser is a token cursor over a single statement.
// maxExprDepth is the maximum expression / subquery / set-operation nesting depth a statement
// may reach (spec/design/cost.md §7; CLAUDE.md §13). The §13 native-stack-safety gate for
// untrusted input: the recursive-descent parser and the resolve/eval walks recurse to a
// statement's nesting depth, so deeply-nested SQL would overflow the call stack BEFORE the cost
// meter runs (54P01 cannot catch it). Counting logical depth against this fixed bound — rather
// than PG's runtime stack-pointer probe — is deterministic and cross-core identical (§8): the
// constant is the SAME in every core (Rust / Go / TS). 256 sits with a >2× margin under the
// weakest core's native ceiling (the TS/Node default stack: ~547 nested subqueries) yet far above
// any realistic query. Exceeding it aborts with 54001 statement_too_complex.
const maxExprDepth = 256

// maxInListExpansion is the largest `IN (…)` value list expansion (spec/design/cost.md §7f,
// grammar.md §20): the left operand's token count times the number of elements. An IN list resolves
// to one `x = vi` per element, each holding its own copy of `x`, so the resolved size grows as that
// product — the one place it is not linear in the statement's text. A larger product is 54001 at
// parse time, like the depth limit: a fixed, cross-core-identical constant. A bare-column list stays
// within it up to 1 048 576 elements.
const maxInListExpansion = 1 << 20

// maxIdentifierLength is the maximum length, in bytes, of a single identifier — table / column /
// type / alias / function name (spec/design/cost.md §7; CLAUDE.md §13). The §13 identifier
// hardening gate for untrusted input: an unbounded identifier would otherwise consume O(input)
// memory and land verbatim in the on-disk catalog and keys. Checked in the lexer when an
// identifier token is built (the producer, so every identifier on every parse path is bounded),
// aborting with 42622 name_too_long. Identifiers are ASCII-only (spec/design/grammar.md §3), so
// the byte length is the character count. 63 matches PostgreSQL's NAMEDATALEN − 1 boundary — but
// jed errors where PG silently truncates (a documented PG divergence: jed has no notices, and a
// silent truncation could collide two distinct names — CLAUDE.md §1). A fixed constant, so it is
// deterministic and cross-core identical (§8): the SAME in every core (Rust / Go / TS).
const maxIdentifierLength = 63

type parser struct {
	tokens []token
	pos    int
	// During a RENAME COLUMN rewrite, mark identifier modifiers and an expression's own keywords
	// (advanceSyntaxWord) by token index. They can share a spelling with a column but never name one.
	modifierNames map[int]bool
	// During a stored-expression rewrite, the field name of each `( name ) . field`, by token index,
	// with name's token index: a whole-row reference's column, or a composite column's field.
	fieldBases map[int]int
	// depth is the current expression/query nesting depth (see maxExprDepth). Incremented once
	// per AST level descended (deepen), restored on the way back up; left stale on the error path
	// because a depth error aborts the whole parse.
	depth int
	// maxDepth is the deepest depth the parse has reached. A stored view body's is its nesting depth
	// (spec/design/views.md §4.1), which a reference adds to its own.
	maxDepth int
	// bareRowEnd is the token position just past the `)` of the most recent bare `(a, b, …)` row
	// constructor (0 = none). A bare row is not a parenthesized base, so parsePostfix refuses
	// `.field` on it (PostgreSQL: `(1,2).f1` is a syntax error, `((1,2)).f1` is field access).
	bareRowEnd int
	// bareRowStart is the token index of the `(` of the most recent bare `(a, b, …)` row
	// constructor. A GROUP BY term that is a bare row (however parenthesized) is a column group,
	// flattened into its members; an explicit `ROW(a, b)` is one row-valued key (PostgreSQL). See
	// parseGroupSet.
	bareRowStart int
	// parenQuery records, per token index, whether a PARENTHESIZED QUERY begins there
	// (isQueryStartAtOffset, grammar.md §25). Precomputed once in one backward pass so every probe is
	// O(1) — a long run of `(` costs linear time, not time per nesting level.
	parenQuery []bool
	// positions is each token's 1-based character position in the statement text
	// (spec/design/error-fields.md §10.1), index-aligned with tokens; nil for a parse of stored text,
	// which records none.
	positions []int32
	// furthest is the furthest token index the parse has examined through peek / advance — the token
	// a parse error is positioned at (spec/design/error-fields.md §10.3).
	furthest int
	// intoOK is whether the next parseSelectCore is the leftmost SELECT of the statement's own query,
	// the one place a `SELECT … INTO` clause may appear (spec/design/create-table-as.md §6). Set for
	// a query statement (and a CREATE VIEW body, which refuses it); the first parseSelectCore takes
	// it, so every later or nested one sees false.
	intoOK bool
	// intoTop is whether the statement's own query is being parsed (a query statement or a CREATE
	// VIEW body), so an INTO on a later set-operation arm is "only allowed on first SELECT" rather
	// than "not allowed here".
	intoTop bool
	// intoView is whether the query is a CREATE VIEW body: its leftmost INTO is 0A000.
	intoView bool
	// intoNest is how many query constructs (a SELECT's clauses, a CTE body) enclose the cursor
	// within the statement's own query: an INTO at depth 0 is on a set-operation arm.
	intoNest int
	// selectInto is the INTO target the leftmost SELECT named, taken by the statement-level caller.
	selectInto *selectIntoTarget
}

// selectIntoTarget is the target of a `SELECT … INTO [TEMP | TEMPORARY] [TABLE] [db.]name`
// (spec/design/create-table-as.md §6).
type selectIntoTarget struct {
	temp bool
	db   *string
	name string
}

// NewParser builds a parser over the given tokens of stored text: no source positions are recorded
// (spec/design/error-fields.md §10.1).
func newParser(tokens []token) *parser {
	p := &parser{tokens: tokens}
	p.parenQuery = p.computeParenQuery()
	return p
}

// newParserWithPositions builds a parser over host-written text, recording each token's character
// position (lexWithPositions).
func newParserWithPositions(tokens []token, positions []int32) *parser {
	p := newParser(tokens)
	p.positions = positions
	return p
}

// srcPosAt is the character position of token i (0 for stored text).
func (p *parser) srcPosAt(i int) srcPos {
	if i < len(p.positions) {
		return srcPos(p.positions[i])
	}
	return 0
}

// here is the character position of the current token.
func (p *parser) here() srcPos { return p.srcPosAt(p.pos) }

// note records that the parse examined token i (spec/design/error-fields.md §10.3).
func (p *parser) note(i int) {
	if i > p.furthest {
		p.furthest = i
	}
}

// computeParenQuery builds the parenQuery table: the `(` at i begins a parenthesized query when what
// follows it is a query start (a SELECT, a VALUES list, a WITH clause, or — recursively — another
// parenthesized query) AND its matching `)` is followed by a token that can only continue a query
// (isQueryFollowAt). Computed back to front, so the recursion is a table lookup.
func (p *parser) computeParenQuery() []bool {
	n := len(p.tokens)
	closeAt := make([]int, n)
	var open []int
	for i, t := range p.tokens {
		closeAt[i] = n
		switch t.Kind {
		case tokLParen:
			open = append(open, i)
		case tokRParen:
			if len(open) > 0 {
				closeAt[open[len(open)-1]] = i
				open = open[:len(open)-1]
			}
		}
	}
	q := make([]bool, n)
	for i := n - 1; i >= 0; i-- {
		if p.tokens[i].Kind != tokLParen {
			continue
		}
		inner := p.isSelectAtIndex(i+1) || p.isValuesAtIndex(i+1) || p.isWithClauseAtIndex(i+1) ||
			(i+1 < n && q[i+1])
		q[i] = inner && p.isQueryFollowAtIndex(closeAt[i]+1)
	}
	return q
}

// deepen descends one nesting level, enforcing maxExprDepth (spec/design/cost.md §7). Call at
// every point the AST gains a level — a binary-chain step, a unary, a postfix, a re-entry into a
// fresh sub-expression, a nested subquery, a set-op branch. The caller restores the depth with
// undeepen on the success path (an error short-circuits, leaving it stale, which is harmless: the
// parse is aborting).
func (p *parser) deepen() error {
	p.depth++
	p.maxDepth = max(p.maxDepth, p.depth)
	if p.depth > maxExprDepth {
		return newError(StatementTooComplex, fmt.Sprintf(
			"statement too complex: nesting depth exceeds the maximum of %d", maxExprDepth,
		))
	}
	return nil
}

// undeepen restores one nesting level taken by deepen (success path only).
func (p *parser) undeepen() { p.depth-- }

// ParseSQL parses a single complete statement from sql. An error carries the character position of
// the token the parse stopped at (spec/design/error-fields.md §10.2/§10.3), except a class-54
// program limit.
func parseSQL(sql string) (statement, error) {
	tokens, positions, err := lexWithPositions(sql)
	if err != nil {
		return statement{}, err
	}
	p := newParserWithPositions(tokens, positions)
	stmt, err := p.parseStatement()
	if err == nil {
		err = p.expectEof()
	}
	if err != nil {
		var e *EngineError
		if errors.As(err, &e) && !strings.HasPrefix(e.Code(), "54") {
			e.withPosition(int32(p.srcPosAt(p.furthest)))
		}
		return statement{}, err
	}
	return stmt, nil
}

func (p *parser) parseStatement() (statement, error) {
	switch p.peekKeyword() {
	case "analyze":
		analyze, err := p.parseAnalyze()
		if err != nil {
			return statement{}, err
		}
		return statement{Analyze: analyze}, nil
	// REFRESH MATERIALIZED VIEW (materialized-views.md §3.2).
	case "refresh":
		rm, err := p.parseRefreshMatView()
		if err != nil {
			return statement{}, err
		}
		return statement{RefreshMatView: rm}, nil
	case "reindex":
		rx, err := p.parseReindex()
		if err != nil {
			return statement{}, err
		}
		return statement{Reindex: rx}, nil
	// CREATE / DROP dispatch on the object keyword (TABLE vs [UNIQUE] INDEX — grammar.md
	// §30; UNIQUE needs no lookahead of its own — after CREATE the next word being UNIQUE
	// can only be CREATE UNIQUE INDEX).
	case "create":
		if p.peekKeywordAt(1) == "index" || p.peekKeywordAt(1) == "unique" {
			ci, err := p.parseCreateIndex()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateIndex: ci}, nil
		}
		// CREATE TYPE — a 2-token lookahead keeps TYPE non-reserved (the CREATE UNIQUE INDEX
		// precedent — composite.md §1).
		if p.peekKeywordAt(1) == "type" {
			ct, err := p.parseCreateType()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateType: ct}, nil
		}
		// CREATE [OR REPLACE] FUNCTION … LANGUAGE internal (builtin-registration.md D12):
		// FUNCTION is recognized positionally.
		if p.atCreateFunction() {
			cf, err := p.parseCreateFunction()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateFunction: cf}, nil
		}
		// CREATE OPERATOR / AGGREGATE / CAST (builtin-registration.md D12 item 7): positional.
		if p.peekKeywordAt(1) == "operator" {
			co, err := p.parseCreateOperator()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateOperator: co}, nil
		}
		if p.atCreateAggregate() {
			ca, err := p.parseCreateAggregate()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateAggregate: ca}, nil
		}
		if p.peekKeywordAt(1) == "cast" {
			cc, err := p.parseCreateCast()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateCast: cc}, nil
		}
		// CREATE / ALTER / DROP DOMAIN (domain.md §1) — DOMAIN is recognized positionally.
		if p.peekKeywordAt(1) == "domain" {
			cd, err := p.parseCreateDomain()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateDomain: cd}, nil
		}
		// CREATE SEQUENCE — a 2-token lookahead keeps SEQUENCE non-reserved (sequences.md).
		if p.peekKeywordAt(1) == "sequence" {
			cs, err := p.parseCreateSequence()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateSequence: cs}, nil
		}
		// CREATE VIEW (views.md §1, grammar.md §54) — VIEW is recognized positionally, so `CREATE
		// TABLE view (…)` still names a table. The deferred forms are recognized by their keyword
		// sequence and refused with 0A000 before the body is parsed (§12).
		// CREATE [UNLOGGED] MATERIALIZED VIEW (materialized-views.md §1): MATERIALIZED is recognized
		// positionally; UNLOGGED is PostgreSQL's 0A000.
		if p.peekKeywordAt(1) == "unlogged" && p.peekKeywordAt(2) == "materialized" {
			return statement{}, newError(FeatureNotSupported, "materialized views cannot be unlogged")
		}
		if p.atCreateMatView() {
			cv, err := p.parseCreateMatView()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateView: cv}, nil
		}
		if p.atCreateView() {
			cv, err := p.parseCreateView()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateView: cv}, nil
		}
		ct, err := p.parseCreateTable()
		if err != nil {
			return statement{}, err
		}
		return statement{CreateTable: ct}, nil
	case "drop":
		if p.peekKeywordAt(1) == "index" {
			di, err := p.parseDropIndex()
			if err != nil {
				return statement{}, err
			}
			return statement{DropIndex: di}, nil
		}
		if p.peekKeywordAt(1) == "type" {
			dt, err := p.parseDropType()
			if err != nil {
				return statement{}, err
			}
			return statement{DropType: dt}, nil
		}
		if p.peekKeywordAt(1) == "function" {
			df, err := p.parseDropFunction()
			if err != nil {
				return statement{}, err
			}
			return statement{DropFunction: df}, nil
		}
		switch p.peekKeywordAt(1) {
		case "operator":
			do, err := p.parseDropOperator()
			if err != nil {
				return statement{}, err
			}
			return statement{DropOperator: do}, nil
		case "aggregate":
			da, err := p.parseDropAggregate()
			if err != nil {
				return statement{}, err
			}
			return statement{DropAggregate: da}, nil
		case "cast":
			dc, err := p.parseDropCast()
			if err != nil {
				return statement{}, err
			}
			return statement{DropCast: dc}, nil
		}
		if p.peekKeywordAt(1) == "domain" {
			dd, err := p.parseDropDomain()
			if err != nil {
				return statement{}, err
			}
			return statement{DropDomain: dd}, nil
		}
		if p.peekKeywordAt(1) == "sequence" {
			ds, err := p.parseDropSequence()
			if err != nil {
				return statement{}, err
			}
			return statement{DropSequence: ds}, nil
		}
		if p.peekKeywordAt(1) == "view" || (p.peekKeywordAt(1) == "materialized" && p.peekKeywordAt(2) == "view") {
			dv, err := p.parseDropView()
			if err != nil {
				return statement{}, err
			}
			return statement{DropView: dv}, nil
		}
		dt, err := p.parseDropTable()
		if err != nil {
			return statement{}, err
		}
		return statement{DropTable: dt}, nil
	case "alter":
		// ALTER SEQUENCE — the only ALTER statement this slice (sequences.md §4). A 2-token
		// lookahead recognizes it; any other `ALTER …` (TABLE, SYSTEM, …) is not a statement
		// keyword jed knows and falls through to the generic unknown-keyword 42601 below
		// (the no-escape-hatch surface — resource/no_escape_hatch.test).
		if p.peekKeywordAt(1) == "sequence" {
			as, err := p.parseAlterSequence()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterSequence: as}, nil
		}
		if p.peekKeywordAt(1) == "function" {
			af, err := p.parseAlterFunction()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterFunction: af}, nil
		}
		if k := p.peekKeywordAt(1); k == "operator" || k == "aggregate" {
			return statement{}, newError(FeatureNotSupported, "ALTER "+strings.ToUpper(k)+" is not supported")
		}
		if p.peekKeywordAt(1) == "domain" {
			ad, err := p.parseAlterDomain()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterDomain: ad}, nil
		}
		// ALTER TYPE … ADD VALUE (enum.md §1.1); every other ALTER TYPE form is 0A000.
		if p.peekKeywordAt(1) == "type" {
			at, err := p.parseAlterType()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterType: at}, nil
		}
		// ALTER VIEW … RENAME (views.md §7.1); its other actions are recognized and refused.
		if p.peekKeywordAt(1) == "view" || (p.peekKeywordAt(1) == "materialized" && p.peekKeywordAt(2) == "view") {
			av, err := p.parseAlterView()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterView: av}, nil
		}
		if p.peekKeywordAt(1) == "table" {
			at, err := p.parseAlterTable()
			if err != nil {
				return statement{}, err
			}
			return statement{AlterTable: at}, nil
		}
		return statement{}, newError(SyntaxError, "unexpected keyword 'alter'")
	case "insert":
		ins, err := p.parseInsert()
		if err != nil {
			return statement{}, err
		}
		return statement{Insert: ins}, nil
	case "select":
		return p.parseIntoQuery(p.parseQueryExpr)
	// A top-level VALUES query (grammar.md §25): `VALUES (…), (…) [ORDER BY …]`.
	case "values":
		return p.parseIntoQuery(p.parseQueryExpr)
	// `WITH …` at statement start can only begin a query with common table expressions
	// (spec/design/cte.md). `with` is non-reserved but unambiguous here.
	case "with":
		return p.parseIntoQuery(p.parseWithStatement)
	case "update":
		upd, joined, err := p.parseUpdate()
		if err != nil {
			return statement{}, err
		}
		return statement{Update: upd, Merge: joined}, nil
	case "delete":
		del, joined, err := p.parseDelete()
		if err != nil {
			return statement{}, err
		}
		return statement{Delete: del, Merge: joined}, nil
	case "merge":
		m, err := p.parseMerge()
		if err != nil {
			return statement{}, err
		}
		return statement{Merge: m}, nil
	case "truncate":
		t, err := p.parseTruncate()
		if err != nil {
			return statement{}, err
		}
		return statement{Truncate: t}, nil
	case "explain":
		return p.parseExplain()
	case "begin", "start":
		return p.parseBegin()
	case "commit", "end":
		return p.parseCommit()
	case "rollback":
		return p.parseRollback()
	case "savepoint":
		p.advance() // SAVEPOINT
		name, err := p.expectIdentifier()
		if err != nil {
			return statement{}, err
		}
		return statement{Savepoint: &savepointStmt{Op: savepointDefine, Name: name}}, nil
	case "release":
		p.advance() // RELEASE
		name, err := p.parseSavepointName()
		if err != nil {
			return statement{}, err
		}
		return statement{Savepoint: &savepointStmt{Op: savepointRelease, Name: name}}, nil
	case "":
		// A leading `(` can only begin a parenthesized query (grammar.md §25).
		if p.peek().Kind == tokLParen {
			return p.parseIntoQuery(p.parseQueryExpr)
		}
		return statement{}, newError(SyntaxError, "expected a SQL statement")
	default:
		return statement{}, newError(SyntaxError, fmt.Sprintf("unexpected keyword '%s'", p.peekKeyword()))
	}
}

// parseIntoQuery parses a query statement whose leftmost SELECT may carry INTO
// (spec/design/create-table-as.md §6). A query with an INTO target is the statement
// `CREATE [TEMP] TABLE target AS query`.
func (p *parser) parseIntoQuery(parse func() (statement, error)) (statement, error) {
	p.intoOK, p.intoTop = true, true
	stmt, err := parse()
	if err != nil {
		return statement{}, err
	}
	p.intoOK, p.intoTop = false, false
	into := p.selectInto
	if into == nil {
		return stmt, nil
	}
	p.selectInto = nil
	var query queryExpr
	switch {
	case stmt.Select != nil:
		query = queryExpr{Select: stmt.Select}
	case stmt.SetOp != nil:
		query = queryExpr{SetOp: stmt.SetOp}
	case stmt.With != nil && stmt.With.Body.Query != nil:
		query = queryExpr{With: &withExpr{Ctes: stmt.With.Ctes, Recursive: stmt.With.Recursive, Body: stmt.With.Body.Query}}
	default:
		return statement{}, newError(SyntaxError, "SELECT ... INTO is not allowed here")
	}
	return statement{CreateTable: &createTable{
		Name: into.name, Temp: into.temp, DB: into.db,
		AsQuery: &createTableAs{Query: query, WithData: true},
	}}, nil
}

// parseSelectInto parses the `INTO [TEMPORARY | TEMP] [TABLE] [db.]name` of a `SELECT … INTO`, after
// its select list (spec/design/create-table-as.md §6). owner is whether this SELECT is the statement's
// leftmost one. Anywhere else the clause is 42601 — on a later set-operation arm "INTO is only allowed
// on first SELECT", in a subquery, CTE body, or another statement's query "not allowed here" — and in
// a CREATE VIEW body 0A000, as in PostgreSQL. TEMP, TEMPORARY, UNLOGGED, and TABLE are words of the
// clause unless a `.` follows (a database qualifier).
func (p *parser) parseSelectInto(owner bool) error {
	p.advance() // INTO
	if !owner {
		msg := "SELECT ... INTO is not allowed here"
		if p.intoTop && p.intoNest == 1 {
			msg = "INTO is only allowed on first SELECT of UNION/INTERSECT/EXCEPT"
		}
		return newError(SyntaxError, msg)
	}
	if p.intoView {
		return newError(FeatureNotSupported, "views must not contain SELECT INTO")
	}
	word := func(w string) bool { return p.peekKeyword() == w && p.peekKindAt(1) != tokDot }
	temp := word("temp") || word("temporary")
	if temp {
		p.advance()
	} else if word("unlogged") {
		return unloggedNotSupported()
	}
	if word("table") {
		p.advance()
	}
	db, name, err := p.parseQualifiedTableName()
	if err != nil {
		return err
	}
	p.selectInto = &selectIntoTarget{temp: temp, db: db, name: name}
	return nil
}

// unloggedNotSupported is the error for `CREATE UNLOGGED TABLE` and `SELECT … INTO UNLOGGED`
// (create-table-as.md §6): jed has no unlogged tables — every table is durable (CLAUDE.md §9) — so
// the form is recognized and refused.
func unloggedNotSupported() error {
	return newError(FeatureNotSupported, "unlogged tables are not supported")
}

// atCreateMatView reports whether the statement is `CREATE MATERIALIZED VIEW`
// (materialized-views.md §1).
func (p *parser) atCreateMatView() bool {
	return p.peekKeywordAt(1) == "materialized" && p.peekKeywordAt(2) == "view"
}

// parseCreateMatView parses `CREATE MATERIALIZED VIEW [IF NOT EXISTS] [db.]name [(col, …)] AS
// subquery_expr [WITH [NO] DATA]` (materialized-views.md §1, grammar.md §61). The body is captured as
// a view body is (views.md §1); a trailing `WITH [NO] DATA` is cut off before it, as `CREATE TABLE …
// AS` cuts it. `WITH ( … )` storage parameters, `USING`, and `TABLESPACE` are syntax errors.
func (p *parser) parseCreateMatView() (*createView, error) {
	for _, kw := range []string{"create", "materialized", "view"} {
		if err := p.expectKeyword(kw); err != nil {
			return nil, err
		}
	}
	ifNotExists := false
	if p.peekKeyword() == "if" && p.peekKeywordAt(1) == "not" {
		var err error
		if ifNotExists, err = p.parseIfNotExists(); err != nil {
			return nil, err
		}
	}
	db, name, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	var columns []string
	if p.peek().Kind == tokLParen {
		p.advance()
		for {
			col, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}
	if err := p.expectKeyword("as"); err != nil {
		return nil, err
	}
	dataAt, withData := p.trailingWithData()
	if dataAt >= 0 {
		p.tokens[dataAt] = token{Kind: tokEof}
	}
	start := p.pos
	p.intoOK, p.intoTop, p.intoView = true, true, true
	if _, err := p.parseSubquery(); err != nil {
		return nil, err
	}
	p.intoOK, p.intoTop, p.intoView = false, false, false
	end := p.pos
	if dataAt >= 0 && end != dataAt {
		return nil, newError(SyntaxError, "unexpected trailing input")
	}
	var bodyPositions []int32
	if end < len(p.positions) {
		bodyPositions = append([]int32(nil), p.positions[start:end+1]...)
	}
	return &createView{
		Name: name, DB: db, IfNotExists: ifNotExists, Columns: columns,
		Body: renderTokens(p.tokens[start:end]), BodyPositions: bodyPositions,
		Materialized: true, WithData: withData,
	}, nil
}

// parseRefreshMatView parses `REFRESH MATERIALIZED VIEW [CONCURRENTLY] [db.]name [WITH [NO] DATA]`
// (materialized-views.md §3.2).
func (p *parser) parseRefreshMatView() (*refreshMatView, error) {
	for _, kw := range []string{"refresh", "materialized", "view"} {
		if err := p.expectKeyword(kw); err != nil {
			return nil, err
		}
	}
	// CONCURRENTLY here is always the option, as in PostgreSQL (where it is reserved); a view named
	// "concurrently" is written quoted.
	rm := &refreshMatView{WithData: true}
	if p.peekKeyword() == "concurrently" {
		p.advance()
		rm.Concurrently = true
	}
	var err error
	if rm.DB, rm.Name, err = p.parseQualifiedTableName(); err != nil {
		return nil, err
	}
	if p.peekKeyword() == "with" {
		p.advance()
		if p.peekKeyword() == "no" {
			p.advance()
			rm.WithData = false
		}
		if err := p.expectKeyword("data"); err != nil {
			return nil, err
		}
	}
	return rm, nil
}

// atCreateView reports whether the statement is `CREATE [OR REPLACE] [TEMP | TEMPORARY] [RECURSIVE]
// VIEW` (views.md §1, §10, §17).
func (p *parser) atCreateView() bool {
	at := 1
	if p.peekKeywordAt(1) == "or" && p.peekKeywordAt(2) == "replace" {
		at = 3
	}
	if k := p.peekKeywordAt(at); k == "temp" || k == "temporary" {
		at++
	}
	if p.peekKeywordAt(at) == "recursive" {
		at++
	}
	return p.peekKeywordAt(at) == "view"
}

// parseCreateView parses `CREATE [OR REPLACE] [TEMP | TEMPORARY] [RECURSIVE] VIEW [IF NOT EXISTS]
// [db.]name [(col, …)] [WITH (option, …)] AS subquery_expr` (views.md §1, grammar.md §54). The body
// runs from the token after `AS` to the end of the statement and is captured as its canonical token
// text. A trailing `WITH [CASCADED | LOCAL] CHECK OPTION` is cut off before the body and gives the view
// a check option (§15.6). `RECURSIVE` requires the column list and stores the body wrapped as `WITH
// RECURSIVE` (§17). `OR REPLACE` with `IF NOT EXISTS` is 42601.
func (p *parser) parseCreateView() (*createView, error) {
	if err := p.expectKeyword("create"); err != nil {
		return nil, err
	}
	orReplace := p.peekKeyword() == "or"
	if orReplace {
		p.advance() // OR
		if err := p.expectKeyword("replace"); err != nil {
			return nil, err
		}
	}
	temporary := p.peekKeyword() == "temp" || p.peekKeyword() == "temporary"
	if temporary {
		p.advance()
	}
	recursive := p.peekKeyword() == "recursive"
	if recursive {
		p.advance()
	}
	if err := p.expectKeyword("view"); err != nil {
		return nil, err
	}
	// A two-token lookahead keeps a lone `if` an ordinary view name (`CREATE VIEW if AS …`).
	ifNotExists := false
	if p.peekKeyword() == "if" && p.peekKeywordAt(1) == "not" {
		var err error
		if ifNotExists, err = p.parseIfNotExists(); err != nil {
			return nil, err
		}
	}
	if orReplace && ifNotExists {
		return nil, newError(SyntaxError, "CREATE OR REPLACE VIEW cannot be combined with IF NOT EXISTS")
	}
	db, name, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	var columns []string
	if p.peek().Kind == tokLParen {
		p.advance()
		for {
			col, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}
	if recursive && columns == nil {
		return nil, newError(SyntaxError, "CREATE RECURSIVE VIEW requires a column list")
	}
	var options []viewOption
	if p.peekKeyword() == "with" && p.peekKindAt(1) == tokLParen {
		p.advance() // WITH
		if options, err = p.parseViewOptions(); err != nil {
			return nil, err
		}
	}
	if err := p.expectKeyword("as"); err != nil {
		return nil, err
	}
	// A trailing `WITH [CASCADED | LOCAL] CHECK OPTION` is cut off before the body is parsed (an
	// unreserved `with` would otherwise be read as a table alias).
	checkAt, option := p.trailingCheckOption()
	if checkAt >= 0 {
		p.tokens[checkAt] = token{Kind: tokEof}
	}
	start := p.pos
	// The body's leftmost SELECT may not take INTO (0A000, create-table-as.md §6).
	p.intoOK, p.intoTop, p.intoView = true, true, true
	if _, err := p.parseSubquery(); err != nil {
		return nil, err
	}
	p.intoOK, p.intoTop, p.intoView = false, false, false
	end := p.pos
	if checkAt >= 0 && end != checkAt {
		return nil, newError(SyntaxError, "unexpected trailing input")
	}
	if recursive && checkAt >= 0 {
		return nil, newError(FeatureNotSupported, "WITH CHECK OPTION not supported on recursive views")
	}
	// The body's token positions, through the token after it (the re-lexed body's TokEof), so
	// validating the body reports positions into the statement (spec/design/error-fields.md §10.1).
	var bodyPositions []int32
	if end < len(p.positions) {
		bodyPositions = append([]int32(nil), p.positions[start:end+1]...)
	}
	var body string
	if recursive {
		// `with recursive "name" ( "c" , … ) as ( <body> ) select "c" , … from "name"` (views.md
		// §17). The synthesized tokens take the positions of the body's first token and of the token
		// after it, so an error inside the body still points into it.
		prefix, suffix := recursiveViewWrapper(name, columns)
		if len(bodyPositions) > 0 {
			first, last := bodyPositions[0], bodyPositions[len(bodyPositions)-1]
			positions := make([]int32, 0, len(prefix)+len(bodyPositions)+len(suffix))
			for range prefix {
				positions = append(positions, first)
			}
			positions = append(positions, bodyPositions[:len(bodyPositions)-1]...)
			for i := 0; i <= len(suffix); i++ {
				positions = append(positions, last)
			}
			bodyPositions = positions
		}
		tokens := append([]token(nil), prefix...)
		tokens = append(tokens, p.tokens[start:end]...)
		tokens = append(tokens, suffix...)
		body = renderTokens(tokens)
	} else {
		body = renderTokens(p.tokens[start:end])
	}
	return &createView{Name: name, DB: db, OrReplace: orReplace, IfNotExists: ifNotExists, Columns: columns, Body: body, BodyPositions: bodyPositions, CheckOption: option, Temporary: temporary, Options: options}, nil
}

// parseViewOptions parses `( name [= value] [, …] )` — a view option list (views.md §16). The name is
// an identifier; the value a word, string, or (signed) number, kept as written for the executor to
// validate.
func (p *parser) parseViewOptions() ([]viewOption, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	var out []viewOption
	for {
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		opt := viewOption{Name: name}
		if p.peek().Kind == tokEq {
			p.advance()
			if opt.Value, err = p.parseViewOptionValue(); err != nil {
				return nil, err
			}
			opt.HasValue = true
		}
		out = append(out, opt)
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		return out, nil
	}
}

// parseViewOptionValue parses one view option value (views.md §16): a word (folded), a quoted
// identifier, a string, or an integer with an optional sign, as text.
func (p *parser) parseViewOptionValue() (string, error) {
	negative := p.peek().Kind == tokMinus
	if negative {
		p.advance()
	}
	t := p.peek()
	var value string
	switch {
	case !negative && (t.Kind == tokWord || t.Kind == tokQuotedIdent || t.Kind == tokStr):
		value = t.Word
	case t.Kind == tokInt && negative:
		value = fmt.Sprintf("-%d", t.Int)
	case t.Kind == tokInt:
		value = fmt.Sprintf("%d", t.Int)
	default:
		return "", newError(SyntaxError, "expected an option value")
	}
	p.advance()
	return value, nil
}

// recursiveViewWrapper returns the tokens a `CREATE RECURSIVE VIEW name (cols) AS body` wraps around
// its body (views.md §17): `with recursive "name" ( "c" , … ) as (` before it and `) select "c" , …
// from "name"` after it. Every substituted name is a quoted identifier (views.md §5).
func recursiveViewWrapper(name string, cols []string) (prefix, suffix []token) {
	word := func(w string) token { return token{Kind: tokWord, Word: w} }
	list := func(out []token) []token {
		for i, c := range cols {
			if i > 0 {
				out = append(out, token{Kind: tokComma})
			}
			out = append(out, nameToken(c))
		}
		return out
	}
	prefix = []token{word("with"), word("recursive"), nameToken(name), {Kind: tokLParen}}
	prefix = list(prefix)
	prefix = append(prefix, token{Kind: tokRParen}, word("as"), token{Kind: tokLParen})
	suffix = []token{{Kind: tokRParen}, word("select")}
	suffix = list(suffix)
	suffix = append(suffix, word("from"), nameToken(name))
	return prefix, suffix
}

// parseAlterView parses `ALTER VIEW [IF EXISTS] [db.]name RENAME { TO new | [COLUMN] old TO new }`
// (views.md §7.1), or a comma list of `ALTER [COLUMN] c { SET DEFAULT expr | DROP DEFAULT }`, `SET (
// option, … )`, and `RESET ( name, … )` (§16). `OWNER TO` and `SET SCHEMA` are recognized and refused
// with 0A000.
func (p *parser) parseAlterView() (*alterView, error) {
	if err := p.expectKeyword("alter"); err != nil {
		return nil, err
	}
	materialized := p.peekKeyword() == "materialized"
	if materialized {
		p.advance()
	}
	if err := p.expectKeyword("view"); err != nil {
		return nil, err
	}
	av := &alterView{Materialized: materialized}
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
		av.IfExists = true
	}
	var err error
	if av.DB, av.Name, err = p.parseQualifiedTableName(); err != nil {
		return nil, err
	}
	if materialized && p.peekKeyword() != "rename" {
		// PostgreSQL's other ALTER MATERIALIZED VIEW actions change objects jed does not have
		// (materialized-views.md §9).
		return nil, newError(FeatureNotSupported, "this form of ALTER MATERIALIZED VIEW is not supported")
	}
	if p.peekKeyword() != "rename" {
		edit, err := p.parseViewEdit()
		if err != nil {
			return nil, err
		}
		av.Edits = []viewEdit{edit}
		for p.peek().Kind == tokComma {
			p.advance()
			if edit, err = p.parseViewEdit(); err != nil {
				return nil, err
			}
			av.Edits = append(av.Edits, edit)
		}
		return av, nil
	}
	p.advance() // RENAME
	if p.peekKeyword() == "to" {
		p.advance()
		if av.RenameTo, err = p.expectIdentifier(); err != nil {
			return nil, err
		}
		return av, nil
	}
	if p.peekKeyword() == "column" {
		p.advance()
	}
	old, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("to"); err != nil {
		return nil, err
	}
	next, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	av.RenameColumn = &renamePair{Old: old, New: next}
	return av, nil
}

// parseViewEdit parses one non-rename ALTER VIEW action (views.md §16).
func (p *parser) parseViewEdit() (viewEdit, error) {
	switch kw := p.peekKeyword(); {
	case kw == "alter":
		p.advance()
		if p.peekKeyword() == "column" {
			p.advance()
		}
		column, err := p.expectIdentifier()
		if err != nil {
			return viewEdit{}, err
		}
		switch p.peekKeyword() {
		case "set":
			p.advance()
			if err := p.expectKeyword("default"); err != nil {
				return viewEdit{}, err
			}
			start := p.pos
			e, err := p.parseExpr()
			if err != nil {
				return viewEdit{}, err
			}
			return viewEdit{
				Kind: viewEditSetDefault, Column: column,
				Default: defaultDef{Expr: e, Text: renderTokens(p.tokens[start:p.pos])},
			}, nil
		case "drop":
			p.advance()
			if err := p.expectKeyword("default"); err != nil {
				return viewEdit{}, err
			}
			return viewEdit{Kind: viewEditDropDefault, Column: column}, nil
		}
		return viewEdit{}, newError(SyntaxError, "expected SET or DROP")
	case kw == "set" && p.peekKindAt(1) == tokLParen:
		p.advance()
		options, err := p.parseViewOptions()
		if err != nil {
			return viewEdit{}, err
		}
		return viewEdit{Kind: viewEditSetOptions, Options: options}, nil
	case kw == "reset":
		p.advance()
		options, err := p.parseViewOptions()
		if err != nil {
			return viewEdit{}, err
		}
		names := make([]string, 0, len(options))
		for _, o := range options {
			if o.HasValue {
				return viewEdit{}, newError(SyntaxError, "RESET must not include values for parameters")
			}
			names = append(names, o.Name)
		}
		return viewEdit{Kind: viewEditResetOptions, Names: names}, nil
	case kw == "owner" || kw == "set":
		return viewEdit{}, newError(FeatureNotSupported, "this form of ALTER VIEW is not supported")
	}
	return viewEdit{}, newError(SyntaxError, "expected RENAME, ALTER, SET, or RESET after ALTER VIEW name")
}

// trailingCheckOption returns the index and option of a trailing `WITH [CASCADED | LOCAL] CHECK
// OPTION` at the end of the token stream (views.md §15.6), or -1 and checkOptionNone if the statement
// does not end with one. Bare `WITH CHECK OPTION` is CASCADED.
func (p *parser) trailingCheckOption() (int, checkOption) {
	end := len(p.tokens)
	if end > 0 && p.tokens[end-1].Kind == tokEof {
		end--
	}
	word := func(i int, w string) bool {
		return i >= 0 && i < len(p.tokens) && p.tokens[i].Kind == tokWord && p.tokens[i].Word == w
	}
	if end < p.pos+3 || !word(end-1, "option") || !word(end-2, "check") {
		return -1, checkOptionNone
	}
	if word(end-3, "with") {
		return end - 3, checkOptionCascaded
	}
	if end >= p.pos+4 && word(end-4, "with") {
		if word(end-3, "cascaded") {
			return end - 4, checkOptionCascaded
		}
		if word(end-3, "local") {
			return end - 4, checkOptionLocal
		}
	}
	return -1, checkOptionNone
}

// parseDropView parses `DROP VIEW [IF EXISTS] [db.]name [, …] [CASCADE | RESTRICT]` (views.md §1).
// `IF EXISTS` is a two-token lookahead, so `DROP VIEW if` drops a view named `if`.
func (p *parser) parseDropView() (*dropView, error) {
	if err := p.expectKeyword("drop"); err != nil {
		return nil, err
	}
	materialized := p.peekKeyword() == "materialized"
	if materialized {
		p.advance()
	}
	if err := p.expectKeyword("view"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if" && p.peekKeywordAt(1) == "exists"
	if ifExists {
		p.advance() // IF
		p.advance() // EXISTS
	}
	var names []qualifiedName
	for {
		db, name, err := p.parseQualifiedTableName()
		if err != nil {
			return nil, err
		}
		names = append(names, qualifiedName{DB: db, Name: name})
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	cascade := false
	switch p.peekKeyword() {
	case "cascade":
		p.advance()
		cascade = true
	case "restrict":
		p.advance()
	}
	return &dropView{Names: names, IfExists: ifExists, Cascade: cascade, Materialized: materialized}, nil
}

// parseAnalyze parses `ANALYZE qualified_table [(identifier [, identifier ...])]`.
func (p *parser) parseAnalyze() (*analyzeStmt, error) {
	if err := p.expectKeyword("analyze"); err != nil {
		return nil, err
	}
	db, name, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	columns := []string{}
	if p.peek().Kind == tokLParen {
		p.advance()
		for {
			column, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			columns = append(columns, column)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}
	return &analyzeStmt{Name: name, DB: db, Columns: columns}, nil
}

// parseReindex parses `REINDEX [(option, …)] {INDEX | TABLE} [CONCURRENTLY] [db.]name` or
// `REINDEX [(option, …)] {DATABASE | SYSTEM} [CONCURRENTLY] [name]` (spec/design/indexes.md §10,
// grammar.md §59). Options are `VERBOSE [boolean]` and `CONCURRENTLY [boolean]`, repeatable (the
// last value wins, as PostgreSQL); an unknown option is 42601, TABLESPACE and REINDEX SCHEMA are
// 0A000 (jed has neither tablespaces nor schemas). The positional CONCURRENTLY is recognized only
// before a name for INDEX/TABLE, so a relation named `concurrently` stays nameable.
func (p *parser) parseReindex() (*reindexStmt, error) {
	if err := p.expectKeyword("reindex"); err != nil {
		return nil, err
	}
	rx := &reindexStmt{}
	if p.peek().Kind == tokLParen {
		p.advance()
		for {
			name := p.peekKeyword()
			if name == "" {
				return nil, newError(SyntaxError, "expected a REINDEX option")
			}
			p.advance()
			switch name {
			case "verbose":
				v, err := p.parseReindexBoolean(name)
				if err != nil {
					return nil, err
				}
				rx.Verbose = v
			case "concurrently":
				v, err := p.parseReindexBoolean(name)
				if err != nil {
					return nil, err
				}
				rx.Concurrently = v
			case "tablespace":
				return nil, newError(FeatureNotSupported, "REINDEX TABLESPACE is not supported: jed has no tablespaces")
			default:
				return nil, newError(SyntaxError, `unrecognized REINDEX option "`+name+`"`)
			}
			if p.peek().Kind == tokRParen {
				p.advance()
				break
			}
			if p.peek().Kind != tokComma {
				return nil, newError(SyntaxError, "expected ',' or ')' in REINDEX option list")
			}
			p.advance()
		}
	}
	switch p.peekKeyword() {
	case "index":
		rx.Kind = reindexIndex
	case "table":
		rx.Kind = reindexTable
	case "database":
		rx.Kind = reindexDatabase
	case "system":
		rx.Kind = reindexSystem
	case "schema":
		return nil, newError(FeatureNotSupported, "REINDEX SCHEMA is not supported: jed has no schemas")
	default:
		return nil, newError(SyntaxError, "expected INDEX, TABLE, SCHEMA, DATABASE, or SYSTEM after REINDEX")
	}
	p.advance()
	relation := rx.Kind == reindexIndex || rx.Kind == reindexTable
	if p.peekKeyword() == "concurrently" && (!relation || isIdentKind(p.peekKindAt(1))) {
		p.advance()
		rx.Concurrently = true
	}
	if relation {
		db, name, err := p.parseQualifiedTableName()
		if err != nil {
			return nil, err
		}
		rx.DB, rx.Name, rx.HasName = db, name, true
	} else if isIdentKind(p.peek().Kind) {
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		rx.Name, rx.HasName = name, true
	}
	return rx, nil
}

// parseReindexBoolean parses a REINDEX option's optional boolean value (PostgreSQL's defGetBoolean):
// omitted means TRUE; TRUE/FALSE/ON/OFF (bare or quoted) and the integers 1/0 are accepted; anything
// else is 42601.
func (p *parser) parseReindexBoolean(option string) (bool, error) {
	t := p.peek()
	if t.Kind == tokComma || t.Kind == tokRParen {
		return true, nil
	}
	var value, ok bool
	switch t.Kind {
	case tokWord, tokStr:
		switch asciiLower(t.Word) {
		case "true", "on":
			value, ok = true, true
		case "false", "off":
			value, ok = false, true
		}
	case tokInt:
		switch t.Int {
		case 1:
			value, ok = true, true
		case 0:
			value, ok = false, true
		}
	}
	if !ok {
		return false, newError(SyntaxError, option+" requires a Boolean value")
	}
	p.advance()
	return value, nil
}

// parseBegin parses `BEGIN [TRANSACTION|WORK] [READ ONLY|READ WRITE]` or `START TRANSACTION
// [READ ONLY|READ WRITE]` — open an explicit transaction (spec/design/grammar.md §27). The access
// mode defaults to READ WRITE.
func (p *parser) parseBegin() (statement, error) {
	if p.peekKeyword() == "start" {
		p.advance()
		if err := p.expectKeyword("transaction"); err != nil {
			return statement{}, err
		}
	} else {
		p.advance() // BEGIN
		if kw := p.peekKeyword(); kw == "transaction" || kw == "work" {
			p.advance()
		}
	}
	writable, modeSet, err := p.parseAccessMode()
	if err != nil {
		return statement{}, err
	}
	return statement{Begin: &begin{Writable: writable, ModeSet: modeSet}}, nil
}

// parseAccessMode parses the optional access mode after a transaction opener: `READ ONLY` →
// (false, true), `READ WRITE` → (true, true), absent → (false, false) (unspecified — the
// executor applies the handle's default: READ WRITE, or READ ONLY on a read-only handle;
// transactions.md §4.3, api.md §2.1).
func (p *parser) parseAccessMode() (writable, modeSet bool, err error) {
	if p.peekKeyword() != "read" {
		return false, false, nil
	}
	p.advance() // READ
	switch p.peekKeyword() {
	case "only":
		p.advance()
		return false, true, nil
	case "write":
		p.advance()
		return true, true, nil
	default:
		return false, false, newError(SyntaxError, fmt.Sprintf("expected ONLY or WRITE after READ, found '%s'", p.peekKeyword()))
	}
}

// parseCommit parses `COMMIT [TRANSACTION|WORK]` / `END [TRANSACTION|WORK]` (grammar.md §27).
func (p *parser) parseCommit() (statement, error) {
	p.advance() // COMMIT or END
	p.consumeTransactionOrWork()
	return statement{Commit: &commit{}}, nil
}

// parseRollback parses `ROLLBACK [TRANSACTION|WORK]` (grammar.md §27).
func (p *parser) parseRollback() (statement, error) {
	if err := p.expectKeyword("rollback"); err != nil {
		return statement{}, err
	}
	p.consumeTransactionOrWork()
	// ROLLBACK [TRANSACTION|WORK] TO [SAVEPOINT] name (transactions.md §11).
	if p.peekKeyword() == "to" {
		p.advance() // TO
		name, err := p.parseSavepointName()
		if err != nil {
			return statement{}, err
		}
		return statement{Savepoint: &savepointStmt{Op: savepointRollbackTo, Name: name}}, nil
	}
	return statement{Rollback: &rollback{}}, nil
}

// parseSavepointName parses the [SAVEPOINT] name tail of RELEASE / ROLLBACK TO (grammar.md §27). The
// noise word SAVEPOINT is consumed only when a name follows it, so `RELEASE savepoint` names a
// savepoint called savepoint (PostgreSQL's grammar).
func (p *parser) parseSavepointName() (string, error) {
	if p.peekKeyword() == "savepoint" && isIdentKind(p.peekKindAt(1)) {
		p.advance() // SAVEPOINT
	}
	return p.expectIdentifier()
}

// consumeTransactionOrWork consumes the optional trailing TRANSACTION / WORK noise word.
func (p *parser) consumeTransactionOrWork() {
	if kw := p.peekKeyword(); kw == "transaction" || kw == "work" {
		p.advance()
	}
}

// parseExplain parses `EXPLAIN [ANALYZE] <statement>` (spec/design/explain.md). EXPLAIN is a
// positional leading keyword — non-reserved, no lookahead — followed by an optional ANALYZE modifier
// and then a restricted inner statement (a query or DML). ANALYZE is consumed positionally: no inner
// statement begins with the word ANALYZE, so there is no ambiguity.
func (p *parser) parseExplain() (statement, error) {
	p.advance() // EXPLAIN
	analyze, verbose, costs, lane := false, false, true, false
	seen := make(map[string]bool)
	optionList := false
	// A `(` opens the option list unless a parenthesized query follows (`EXPLAIN (SELECT 1)`,
	// grammar.md §25): an option is a plain word, never `(`, SELECT, `VALUES (`, or a WITH clause.
	parenQuery := p.peekKindAt(1) == tokLParen || p.peekKeywordAt(1) == "select" ||
		p.isValuesAtIndex(p.pos+1) || p.isWithClauseAtOffset(1)
	if p.peek().Kind == tokLParen && !parenQuery {
		optionList = true
		p.advance()
		for {
			name := p.peekKeyword()
			switch name {
			case "analyze", "verbose", "costs", "lane":
				p.advance()
			default:
				if name == "" {
					return statement{}, newError(SyntaxError, "expected an EXPLAIN option")
				}
				return statement{}, newError(SyntaxError, "unrecognized EXPLAIN option: "+name)
			}
			if seen[name] {
				return statement{}, newError(SyntaxError, "EXPLAIN option specified more than once: "+name)
			}
			seen[name] = true
			value := true
			if kw := p.peekKeyword(); kw == "true" || kw == "false" || kw == "on" || kw == "off" {
				p.advance()
				value = kw == "true" || kw == "on"
			}
			switch name {
			case "analyze":
				analyze = value
			case "verbose":
				verbose = value
			case "costs":
				costs = value
			case "lane":
				lane = value
			}
			if p.peek().Kind == tokRParen {
				p.advance()
				break
			}
			if p.peek().Kind != tokComma {
				return statement{}, newError(SyntaxError, "expected ',' or ')' in EXPLAIN option list")
			}
			p.advance()
		}
	}
	if p.peekKeyword() == "analyze" {
		if optionList {
			return statement{}, newError(SyntaxError, "cannot mix EXPLAIN option list with positional ANALYZE")
		}
		p.advance()
		analyze = true
	}
	inner, err := p.parseExplainInner()
	if err != nil {
		return statement{}, err
	}
	return statement{Explain: &explain{Analyze: analyze, Verbose: verbose, Costs: costs, Lane: lane, Inner: &inner}}, nil
}

// parseExplainInner parses the statement EXPLAIN wraps — restricted to a query (SELECT / VALUES /
// WITH / a parenthesized query) or a DML statement (INSERT / UPDATE / DELETE / MERGE). DDL, transaction
// control, and a nested EXPLAIN have no query plan to render and are rejected 42601.
func (p *parser) parseExplainInner() (statement, error) {
	switch p.peekKeyword() {
	case "select", "values":
		return p.parseIntoQuery(p.parseQueryExpr)
	case "with":
		return p.parseIntoQuery(p.parseWithStatement)
	case "insert":
		ins, err := p.parseInsert()
		if err != nil {
			return statement{}, err
		}
		return statement{Insert: ins}, nil
	case "update":
		upd, joined, err := p.parseUpdate()
		if err != nil {
			return statement{}, err
		}
		return statement{Update: upd, Merge: joined}, nil
	case "delete":
		del, joined, err := p.parseDelete()
		if err != nil {
			return statement{}, err
		}
		return statement{Delete: del, Merge: joined}, nil
	case "merge":
		m, err := p.parseMerge()
		if err != nil {
			return statement{}, err
		}
		return statement{Merge: m}, nil
	// `EXPLAIN CREATE TABLE … AS` (create-table-as.md §7); the column-definition form has no plan
	// to render.
	case "create":
		// `EXPLAIN CREATE MATERIALIZED VIEW` renders its body's plan (materialized-views.md §7).
		if p.atCreateMatView() {
			cv, err := p.parseCreateMatView()
			if err != nil {
				return statement{}, err
			}
			return statement{CreateView: cv}, nil
		}
		if p.atCreateView() {
			return statement{}, newError(SyntaxError, "EXPLAIN does not support 'create'")
		}
		ct, err := p.parseCreateTable()
		if err != nil {
			return statement{}, err
		}
		if ct.AsQuery == nil {
			return statement{}, newError(SyntaxError, "EXPLAIN does not support CREATE TABLE without AS")
		}
		return statement{CreateTable: ct}, nil
	case "":
		if p.peek().Kind == tokLParen {
			return p.parseIntoQuery(p.parseQueryExpr)
		}
		return statement{}, newError(SyntaxError, "expected a statement after EXPLAIN")
	default:
		return statement{}, newError(SyntaxError, fmt.Sprintf("EXPLAIN does not support '%s'", p.peekKeyword()))
	}
}

// parseCreateTable parses `CREATE TABLE <name> ( <element> [, <element>]* )`, where
// each <element> is a column definition or the table-level `PRIMARY KEY ( <col> [,
// <col>]* )` constraint (spec/design/grammar.md §28). An element starting with the two
// keywords PRIMARY KEY is the table constraint — nothing is lost, since a column named
// "primary" would need a type named "key", which does not exist. Type names are kept as
// written and resolved during execution (the catalog owns the type lattice); the
// constraint's member names are likewise resolved there (42703/42701/42P16).
func (p *parser) parseCreateTable() (*createTable, error) {
	if err := p.expectKeyword("create"); err != nil {
		return nil, err
	}
	// An optional table_scope between CREATE and TABLE makes the table TEMPORARY
	// (spec/design/temp-tables.md, grammar.ebnf `table_scope`). TEMP / TEMPORARY are NOT reserved (§3):
	// recognized positionally here — the word after TABLE is always the table name, so
	// `CREATE TABLE temp (...)` is an ordinary persistent table named "temp".
	temp := p.peekKeyword() == "temp" || p.peekKeyword() == "temporary"
	if temp {
		p.advance()
	} else if p.peekKeyword() == "unlogged" {
		return nil, unloggedNotSupported()
	}
	if err := p.expectKeyword("table"); err != nil {
		return nil, err
	}
	// `IF NOT EXISTS` (grammar.md §13) is recognized by a two-token lookahead, so a lone `if` stays an
	// ordinary non-reserved table name: `CREATE TABLE if (...)` creates a table named `if` (the DROP
	// TABLE IF EXISTS precedent).
	ifNotExists := false
	if p.peekKeyword() == "if" && p.peekKeywordAt(1) == "not" {
		var err error
		if ifNotExists, err = p.parseIfNotExists(); err != nil {
			return nil, err
		}
	}
	// An optional database qualifier `db.table` (attached-databases.md §3, Slice 1b): create the table
	// INTO the named database (`main` / `temp` / a host attachment). A bare name uses the implicit
	// scope. The `.` after the first identifier makes it the qualifier and the next the table name.
	dbQualifier, name, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	if p.atCreateTableAs() {
		return p.parseCreateTableAs(name, dbQualifier, temp, ifNotExists)
	}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}

	var columns []columnDef
	var tablePKs [][]string
	var checks []checkDef
	var uniques []uniqueDef
	var foreignKeys []foreignKeyDef
	var excludes []excludeDef
	for {
		if p.peekKeyword() == "primary" && p.peekKeywordAt(1) == "key" {
			p.advance()
			p.advance()
			pkCols, err := p.parsePKColumnList()
			if err != nil {
				return nil, err
			}
			tablePKs = append(tablePKs, pkCols)
		} else if p.atCheckConstraint() {
			check, err := p.parseCheckConstraint()
			if err != nil {
				return nil, err
			}
			checks = append(checks, check)
		} else if p.atUniqueTableConstraint() {
			u, err := p.parseUniqueTableConstraint()
			if err != nil {
				return nil, err
			}
			uniques = append(uniques, u)
		} else if p.atForeignKeyTableConstraint() {
			fk, err := p.parseForeignKeyTableConstraint()
			if err != nil {
				return nil, err
			}
			foreignKeys = append(foreignKeys, fk)
		} else if p.atExclusionTableConstraint() {
			ex, err := p.parseExclusionTableConstraint()
			if err != nil {
				return nil, err
			}
			excludes = append(excludes, ex)
		} else {
			col, err := p.parseColumnDef(name, &checks, &uniques, &foreignKeys)
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
		}
		switch p.advance().Kind {
		case tokComma:
			continue
		case tokRParen:
		default:
			return nil, newError(SyntaxError, "expected ',' or ')'")
		}
		break
	}
	if len(columns) == 0 {
		return nil, newError(SyntaxError, "a table must have at least one column")
	}
	onCommit, err := p.parseOnCommit()
	if err != nil {
		return nil, err
	}
	return &createTable{Name: name, Temp: temp, IfNotExists: ifNotExists, DB: dbQualifier, Columns: columns, TablePKs: tablePKs, Checks: checks, Uniques: uniques, ForeignKeys: foreignKeys, Excludes: excludes, OnCommit: onCommit}, nil
}

// atCreateTableAs reports whether the cursor, just past a CREATE TABLE's name, begins the `CREATE
// TABLE … AS` form (spec/design/create-table-as.md §1): the keyword AS, the keyword ON (an ON COMMIT
// clause precedes AS; the column-definition form needs `(` here), or a parenthesized list of bare
// column names followed by AS or ON. A column definition always has a type after its name, so
// `( name , … )` of single identifiers is never the column-definition form.
func (p *parser) atCreateTableAs() bool {
	kw := func(i int) bool {
		w := p.peekKeywordAt(i)
		return w == "as" || w == "on"
	}
	if kw(0) {
		return true
	}
	if p.peekKindAt(0) != tokLParen {
		return false
	}
	i := 1
	for {
		if !isIdentKind(p.peekKindAt(i)) {
			return false
		}
		switch p.peekKindAt(i + 1) {
		case tokComma:
			i += 2
		case tokRParen:
			return kw(i + 2)
		default:
			return false
		}
	}
}

// parseCreateTableAs parses the rest of `CREATE [TEMP] TABLE [IF NOT EXISTS] name [( col [, …] )]
// [ON COMMIT …] AS query [WITH [NO] DATA]` (spec/design/create-table-as.md §1, grammar.md §13). The
// query is a `subquery_expr`. A trailing `WITH [NO] DATA` is cut off before the query is parsed, as
// CREATE VIEW cuts off its check option: an unreserved `with` would otherwise read as a table alias.
func (p *parser) parseCreateTableAs(name string, db *string, temp, ifNotExists bool) (*createTable, error) {
	var columnNames []string
	if p.peekKindAt(0) == tokLParen {
		p.advance()
		col, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		columnNames = append(columnNames, col)
		for p.peek().Kind == tokComma {
			p.advance()
			if col, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
			columnNames = append(columnNames, col)
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}
	onCommit, err := p.parseOnCommit()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("as"); err != nil {
		return nil, err
	}
	dataAt, withData := p.trailingWithData()
	if dataAt >= 0 {
		p.tokens[dataAt] = token{Kind: tokEof}
	}
	query, err := p.parseSubquery()
	if err != nil {
		return nil, err
	}
	if dataAt >= 0 && p.pos != dataAt {
		return nil, newError(SyntaxError, "unexpected trailing input")
	}
	return &createTable{Name: name, Temp: temp, IfNotExists: ifNotExists, DB: db, OnCommit: onCommit, AsQuery: &createTableAs{ColumnNames: columnNames, Query: query, WithData: withData}}, nil
}

// trailingWithData returns the token index of a trailing `WITH DATA` / `WITH NO DATA` ending the
// statement (spec/design/create-table-as.md §1) and whether the table is filled; -1 and true when
// absent.
func (p *parser) trailingWithData() (int, bool) {
	end := len(p.tokens)
	if end > 0 && p.tokens[end-1].Kind == tokEof {
		end--
	}
	word := func(i int, w string) bool {
		return i >= 0 && i < len(p.tokens) && p.tokens[i].Kind == tokWord && p.tokens[i].Word == w
	}
	if end < p.pos+2 || !word(end-1, "data") {
		return -1, true
	}
	if word(end-2, "with") {
		return end - 2, true
	}
	if end >= p.pos+3 && word(end-2, "no") && word(end-3, "with") {
		return end - 3, false
	}
	return -1, true
}

// parseOnCommit parses the optional trailing `ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP }` of a
// CREATE TABLE (grammar.ebnf `on_commit`, spec/design/temp-tables.md §5.1), returning nil when absent.
// The words are recognized positionally after the closing parenthesis, so none is reserved.
func (p *parser) parseOnCommit() (*onCommitAction, error) {
	if p.peekKeyword() != "on" {
		return nil, nil
	}
	p.advance()
	if err := p.expectKeyword("commit"); err != nil {
		return nil, err
	}
	var action onCommitAction
	switch p.peekKeyword() {
	case "preserve":
		action = onCommitPreserveRows
	case "delete":
		action = onCommitDeleteRows
	case "drop":
		p.advance()
		action = onCommitDrop
		return &action, nil
	default:
		return nil, newError(SyntaxError, "expected PRESERVE ROWS, DELETE ROWS, or DROP after ON COMMIT")
	}
	p.advance()
	if err := p.expectKeyword("rows"); err != nil {
		return nil, err
	}
	return &action, nil
}

// atExclusionTableConstraint reports whether the cursor sits on a table-level EXCLUDE constraint:
// the keyword EXCLUDE (followed by USING or `(`), or CONSTRAINT <ident> EXCLUDE
// (spec/design/gist.md §7). The keyword stays non-reserved — a column named "exclude" is followed
// by a type name (an identifier), never USING or `(`, so the lookahead loses nothing.
func (p *parser) atExclusionTableConstraint() bool {
	if p.peekKeyword() == "exclude" && (p.peekKeywordAt(1) == "using" || p.peekKindAt(1) == tokLParen) {
		return true
	}
	return p.peekKeyword() == "constraint" && p.peekKeywordAt(2) == "exclude"
}

// parseExclusionTableConstraint parses one `[CONSTRAINT name] EXCLUDE [USING method] ( col WITH op
// [, col2 WITH op2 ...] )` (the cursor is verified by atExclusionTableConstraint). Each operand is a
// bare column name; the WITH operator is captured as its source text (= / &&) and mapped to a
// strategy at execution (spec/design/gist.md §7). The USING method (btree / gist) is captured
// verbatim and validated at execution; an optional `WHERE ( predicate )` follows (the partial form,
// §7.1).
func (p *parser) parseExclusionTableConstraint() (excludeDef, error) {
	var name string
	if p.peekKeyword() == "constraint" {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return excludeDef{}, err
		}
		name = n
	}
	if err := p.expectKeyword("exclude"); err != nil {
		return excludeDef{}, err
	}
	var using string
	if p.peekKeyword() == "using" {
		p.advance()
		u, err := p.expectIdentifier()
		if err != nil {
			return excludeDef{}, err
		}
		using = u
	}
	if err := p.expect(tokLParen); err != nil {
		return excludeDef{}, err
	}
	var elements []excludeElementDef
	for {
		col, err := p.expectIdentifier()
		if err != nil {
			return excludeDef{}, err
		}
		// An optional operator-class name before WITH (PostgreSQL's index_elem opt_qualified_name,
		// builtin-registration.md §7 step 7d): any word but WITH, positional so non-reserved.
		var opclass string
		if t := p.peek(); (t.Kind == tokWord && t.Word != "with") || t.Kind == tokQuotedIdent {
			if opclass, err = p.expectIdentifier(); err != nil {
				return excludeDef{}, err
			}
		}
		if err := p.expectKeyword("with"); err != nil {
			return excludeDef{}, err
		}
		// The operator is a single token (=, && or a host operator's symbol); render it to source
		// text for execution.
		start := p.pos
		p.advance()
		op := renderTokens(p.tokens[start:p.pos])
		elements = append(elements, excludeElementDef{Column: col, Opclass: opclass, Op: op})
		switch p.advance().Kind {
		case tokComma:
			continue
		case tokRParen:
		default:
			return excludeDef{}, newError(SyntaxError, "expected ',' or ')'")
		}
		break
	}
	// The partial form `WHERE ( predicate )` (gist.md §7.1) — PostgreSQL's ExclusionWhereClause
	// requires the parentheses. The text captured is the inner expression's (the partial-index
	// predicate's canonical form, indexes.md §9).
	var predicate *indexPredicate
	if p.peekKeyword() == "where" {
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return excludeDef{}, err
		}
		start := p.pos
		expr, err := p.parseExpr()
		if err != nil {
			return excludeDef{}, err
		}
		text := renderTokens(p.tokens[start:p.pos])
		if err := p.expect(tokRParen); err != nil {
			return excludeDef{}, err
		}
		predicate = &indexPredicate{Text: text, Expr: expr}
	}
	return excludeDef{Name: name, Using: using, Elements: elements, Predicate: predicate}, nil
}

// atForeignKeyTableConstraint reports whether the cursor sits on a table-level FOREIGN KEY
// constraint: the two keywords FOREIGN KEY, or CONSTRAINT <ident> FOREIGN KEY
// (spec/design/grammar.md §43). The keywords stay non-reserved — a column named "foreign"
// would need a type named "key" (none exists), so the lookahead loses nothing (the PRIMARY
// KEY precedent).
func (p *parser) atForeignKeyTableConstraint() bool {
	if p.peekKeyword() == "foreign" && p.peekKeywordAt(1) == "key" {
		return true
	}
	return p.peekKeyword() == "constraint" &&
		p.peekKeywordAt(2) == "foreign" && p.peekKeywordAt(3) == "key"
}

// parseForeignKeyTableConstraint parses one table-level `[CONSTRAINT name] FOREIGN KEY ( col
// [, col]* ) references_clause` (the cursor is verified by atForeignKeyTableConstraint). The
// local-column list reuses the PRIMARY KEY list shape (spec/design/grammar.md §43).
func (p *parser) parseForeignKeyTableConstraint() (foreignKeyDef, error) {
	name := ""
	if p.peekKeyword() == "constraint" {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return foreignKeyDef{}, err
		}
		name = n
	}
	if err := p.expectKeyword("foreign"); err != nil {
		return foreignKeyDef{}, err
	}
	if err := p.expectKeyword("key"); err != nil {
		return foreignKeyDef{}, err
	}
	columns, err := p.parsePKColumnList()
	if err != nil {
		return foreignKeyDef{}, err
	}
	fk, err := p.parseReferencesClause()
	if err != nil {
		return foreignKeyDef{}, err
	}
	fk.Name = name
	fk.Columns = columns
	return fk, nil
}

// parseReferencesClause parses a references_clause from the REFERENCES keyword onward (shared
// by the column-level and table-level forms — spec/design/grammar.md §43): the referenced
// table, an optional referenced-column list (nil defaults to the parent's primary key), an
// optional MATCH FULL | SIMPLE (MATCH PARTIAL is 0A000, as in PostgreSQL), and the ON DELETE /
// ON UPDATE actions (each at most once, either order; a repeat is 42601). The returned
// definition carries no name and no local columns; the caller fills them in.
func (p *parser) parseReferencesClause() (foreignKeyDef, error) {
	if err := p.expectKeyword("references"); err != nil {
		return foreignKeyDef{}, err
	}
	// The parent is a qualified_table (attached-databases.md §4): an optional database qualifier
	// (`main.` / `temp.` pin the implicit scope; an attachment is a cross-database FK, 0A000 at
	// resolution; unknown → 42P01) before the table name.
	refDB, refTable, err := p.parseQualifiedTableName()
	if err != nil {
		return foreignKeyDef{}, err
	}
	var refColumns []string
	if p.peek().Kind == tokLParen {
		refColumns, err = p.parsePKColumnList()
		if err != nil {
			return foreignKeyDef{}, err
		}
	}
	matchFull := false
	if p.peekKeyword() == "match" {
		p.advance()
		switch p.peekKeyword() {
		case "full":
			matchFull = true
		case "simple":
		case "partial":
			return foreignKeyDef{}, newError(FeatureNotSupported, "MATCH PARTIAL not yet implemented")
		default:
			return foreignKeyDef{}, newError(SyntaxError, "expected FULL, PARTIAL, or SIMPLE after MATCH")
		}
		p.advance()
	}
	onDelete := refNoAction
	onUpdate := refNoAction
	seenDelete := false
	seenUpdate := false
	for p.peekKeyword() == "on" {
		p.advance()
		switch p.peekKeyword() {
		case "delete":
			p.advance()
			if seenDelete {
				return foreignKeyDef{}, newError(SyntaxError, "ON DELETE specified more than once")
			}
			seenDelete = true
			onDelete, err = p.parseReferentialAction()
			if err != nil {
				return foreignKeyDef{}, err
			}
		case "update":
			p.advance()
			if seenUpdate {
				return foreignKeyDef{}, newError(SyntaxError, "ON UPDATE specified more than once")
			}
			seenUpdate = true
			onUpdate, err = p.parseReferentialAction()
			if err != nil {
				return foreignKeyDef{}, err
			}
		default:
			return foreignKeyDef{}, newError(SyntaxError, "expected DELETE or UPDATE after ON")
		}
	}
	return foreignKeyDef{
		RefDB:      refDB,
		RefTable:   refTable,
		RefColumns: refColumns,
		MatchFull:  matchFull,
		OnDelete:   onDelete,
		OnUpdate:   onUpdate,
	}, nil
}

// parseReferentialAction parses one referential_action (spec/design/grammar.md §43). All five
// All five PostgreSQL actions are resolved and persisted by CREATE/ALTER TABLE.
func (p *parser) parseReferentialAction() (refAction, error) {
	switch p.peekKeyword() {
	case "no":
		p.advance()
		if err := p.expectKeyword("action"); err != nil {
			return 0, err
		}
		return refNoAction, nil
	case "restrict":
		p.advance()
		return refRestrict, nil
	case "cascade":
		p.advance()
		return refCascade, nil
	case "set":
		p.advance()
		switch p.peekKeyword() {
		case "null":
			p.advance()
			return refSetNull, nil
		case "default":
			p.advance()
			return refSetDefault, nil
		default:
			return 0, newError(SyntaxError, "expected NULL or DEFAULT after SET")
		}
	default:
		return 0, newError(SyntaxError,
			"expected a referential action: NO ACTION / RESTRICT / CASCADE / SET NULL / SET DEFAULT")
	}
}

// atCheckConstraint reports whether the cursor sits on a CHECK constraint: the keyword
// CHECK followed by "(", or CONSTRAINT <ident> CHECK "(" (spec/design/grammar.md §29). The
// keywords stay non-reserved — a column named "check"/"constraint" is followed by a type
// name (an identifier, never "("), so the lookahead loses nothing.
func (p *parser) atCheckConstraint() bool {
	if p.peekKeyword() == "check" && p.peekKindAt(1) == tokLParen {
		return true
	}
	return p.peekKeyword() == "constraint" &&
		p.peekKeywordAt(2) == "check" && p.peekKindAt(3) == tokLParen
}

// parseCheckConstraint parses one `[CONSTRAINT name] CHECK ( expr )` (the cursor is
// verified by atCheckConstraint). The token span between the parentheses is re-rendered as
// the constraint's persisted text (spec/fileformat/format.md "Check-expression text").
func (p *parser) parseCheckConstraint() (checkDef, error) {
	name := ""
	if p.peekKeyword() == "constraint" {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return checkDef{}, err
		}
		name = n
	}
	if err := p.expectKeyword("check"); err != nil {
		return checkDef{}, err
	}
	if err := p.expect(tokLParen); err != nil {
		return checkDef{}, err
	}
	start := p.pos
	expr, err := p.parseExpr()
	if err != nil {
		return checkDef{}, err
	}
	text := renderTokens(p.tokens[start:p.pos])
	if err := p.expect(tokRParen); err != nil {
		return checkDef{}, err
	}
	return checkDef{Name: name, Expr: expr, Text: text}, nil
}

// atUniqueTableConstraint reports whether the cursor sits on a table-level UNIQUE
// constraint: the keyword UNIQUE followed by "(", or CONSTRAINT <ident> UNIQUE
// (spec/design/grammar.md §31). The keywords stay non-reserved — a column named "unique"
// is followed by a type name (an identifier, never "("), so the lookahead loses nothing.
func (p *parser) atUniqueTableConstraint() bool {
	if p.peekKeyword() == "unique" && p.peekKindAt(1) == tokLParen {
		return true
	}
	return p.peekKeyword() == "constraint" && p.peekKeywordAt(2) == "unique"
}

// atPrimaryKeyTableConstraint reports whether the cursor sits on a table-level PRIMARY KEY
// constraint, including the named form. ALTER TABLE uses this to keep the authoritative-but-
// deferred ADD PRIMARY KEY grammar on its 0A000 path instead of parsing `primary key` as a column.
func (p *parser) atPrimaryKeyTableConstraint() bool {
	if p.peekKeyword() == "primary" && p.peekKeywordAt(1) == "key" {
		return true
	}
	return p.peekKeyword() == "constraint" &&
		p.peekKeywordAt(2) == "primary" && p.peekKeywordAt(3) == "key"
}

// parseUniqueTableConstraint parses one table-level `[CONSTRAINT name] UNIQUE ( col [,
// col]* )` (the cursor is verified by atUniqueTableConstraint). The member list reuses
// the PRIMARY KEY list shape (spec/design/grammar.md §31).
func (p *parser) parseUniqueTableConstraint() (uniqueDef, error) {
	name := ""
	if p.peekKeyword() == "constraint" {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return uniqueDef{}, err
		}
		name = n
	}
	if err := p.expectKeyword("unique"); err != nil {
		return uniqueDef{}, err
	}
	columns, err := p.parsePKColumnList()
	if err != nil {
		return uniqueDef{}, err
	}
	return uniqueDef{Name: name, Columns: columns}, nil
}

// parsePKColumnList parses the parenthesized member list of a table-level PRIMARY KEY
// constraint: `( <col> [, <col>]* )`. Must be non-empty — `PRIMARY KEY ()` is 42601 (the
// first expectIdentifier rejects `)`).
func (p *parser) parsePKColumnList() ([]string, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	first, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	cols := []string{first}
	for {
		switch p.advance().Kind {
		case tokComma:
			col, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			cols = append(cols, col)
		case tokRParen:
			return cols, nil
		default:
			return nil, newError(SyntaxError, "expected ',' or ')'")
		}
	}
}

func (p *parser) parseColumnDef(tableName string, checks *[]checkDef, uniques *[]uniqueDef, foreignKeys *[]foreignKeyDef) (columnDef, error) {
	name, err := p.expectIdentifier()
	if err != nil {
		return columnDef{}, err
	}
	typePos := p.here()
	typeName, err := p.expectTypeName()
	if err != nil {
		return columnDef{}, err
	}
	typeMod, err := p.parseTypeModFor(&typeName)
	if err != nil {
		return columnDef{}, err
	}
	isArray, err := p.consumeArrayBrackets()
	if err != nil {
		return columnDef{}, err
	}
	if isArray {
		typeName += "[]"
	}
	// Zero or more order-free column constraints: PRIMARY KEY, NOT NULL, DEFAULT <literal>,
	// [CONSTRAINT name] CHECK ( expr ), and [CONSTRAINT name] UNIQUE. A boolean constraint
	// may be repeated harmlessly; a repeated DEFAULT keeps the last; each CHECK is a
	// distinct constraint, collected into the statement-wide list in textual order (a
	// column-level check is semantically identical to a table-level one —
	// spec/design/constraints.md §4). A column-level UNIQUE collects the same way as the
	// one-member form (a repeat folds at execution — spec/design/constraints.md §5).
	primaryKey := false
	notNull := false
	var def *defaultDef
	var identity *identitySpec
	var generated *generatedDef
	collation := ""
	for {
		if p.atCheckConstraint() {
			check, err := p.parseCheckConstraint()
			if err != nil {
				return columnDef{}, err
			}
			*checks = append(*checks, check)
			continue
		}
		// CONSTRAINT <name> UNIQUE in column position (the named one-member form;
		// CONSTRAINT <name> CHECK ( was caught above).
		if p.peekKeyword() == "constraint" && p.peekKeywordAt(2) == "unique" {
			p.advance()
			cname, err := p.expectIdentifier()
			if err != nil {
				return columnDef{}, err
			}
			if err := p.expectKeyword("unique"); err != nil {
				return columnDef{}, err
			}
			*uniques = append(*uniques, uniqueDef{Name: cname, Columns: []string{name}})
			continue
		}
		// CONSTRAINT <name> REFERENCES … in column position (the named one-member FK).
		if p.peekKeyword() == "constraint" && p.peekKeywordAt(2) == "references" {
			p.advance()
			cname, err := p.expectIdentifier()
			if err != nil {
				return columnDef{}, err
			}
			fk, err := p.parseReferencesClause()
			if err != nil {
				return columnDef{}, err
			}
			fk.Name = cname
			fk.Columns = []string{name}
			*foreignKeys = append(*foreignKeys, fk)
			continue
		}
		switch p.peekKeyword() {
		case "primary":
			p.advance()
			if err := p.expectKeyword("key"); err != nil {
				return columnDef{}, err
			}
			primaryKey = true
		case "not":
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return columnDef{}, err
			}
			notNull = true
		case "default":
			p.advance()
			// A DEFAULT takes any scalar expression (constraints.md §2). Capture the
			// re-rendered token span as the persisted text (format.md "Check-expression
			// text"), as a CHECK does — the executor classifies a bare literal (constant
			// fast-path) vs an expression (text-persisted).
			start := p.pos
			expr, err := p.parseExpr()
			if err != nil {
				return columnDef{}, err
			}
			text := renderTokens(p.tokens[start:p.pos])
			def = &defaultDef{Expr: expr, Text: text}
		case "generated":
			// `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]`
			// (spec/design/sequences.md §13). Two identity specs on one column is 42601
			// ("multiple identity specifications"). The desugaring (owned sequence + nextval default
			// + NOT NULL + the type gate) is at execution.
			p.advance()
			var always bool
			switch p.peekKeyword() {
			case "always":
				p.advance()
				always = true
			case "by":
				p.advance()
				if err := p.expectKeyword("default"); err != nil {
					return columnDef{}, err
				}
				always = false
			default:
				return columnDef{}, newError(SyntaxError,
					fmt.Sprintf("expected ALWAYS or BY DEFAULT after GENERATED, found \"%s\"", p.peekKeyword()))
			}
			if err := p.expectKeyword("as"); err != nil {
				return columnDef{}, err
			}
			// `GENERATED ALWAYS AS ( expr ) [STORED | VIRTUAL]` — a generated column
			// (spec/design/generated-columns.md §1), told from IDENTITY by the `(`.
			if p.peek().Kind == tokLParen {
				if !always {
					return columnDef{}, newError(SyntaxError, "for a generated column, GENERATED ALWAYS must be specified")
				}
				p.advance()
				start := p.pos
				expr, err := p.parseExpr()
				if err != nil {
					return columnDef{}, err
				}
				text := renderTokens(p.tokens[start:p.pos])
				if err := p.expect(tokRParen); err != nil {
					return columnDef{}, err
				}
				kind := generatedVirtual
				switch p.peekKeyword() {
				case "stored":
					p.advance()
					kind = generatedStored
				case "virtual":
					p.advance()
					kind = generatedVirtual
				}
				if generated != nil {
					return columnDef{}, newError(SyntaxError, fmt.Sprintf(
						"multiple generation clauses specified for column \"%s\" of table \"%s\"", name, tableName,
					))
				}
				generated = &generatedDef{Expr: expr, Text: text, Kind: kind}
				continue
			}
			if err := p.expectKeyword("identity"); err != nil {
				return columnDef{}, err
			}
			var options seqOptions
			if p.peek().Kind == tokLParen {
				options, err = p.parseSequenceOptions(true)
				if err != nil {
					return columnDef{}, err
				}
			}
			if identity != nil {
				return columnDef{}, newError(SyntaxError, fmt.Sprintf(
					"multiple identity specifications for column %s of table %s", name, tableName,
				))
			}
			identity = &identitySpec{Always: always, Options: options}
		case "collate":
			// COLLATE "name" in column position (spec/design/collation.md §1) — a quoted,
			// case-sensitive collation name. Validity (text-only 42804, loaded name 42704) is
			// checked at execution. A repeat keeps the last (like DEFAULT).
			p.advance()
			collation, err = p.expectCollationName()
			if err != nil {
				return columnDef{}, err
			}
		case "unique":
			p.advance()
			*uniques = append(*uniques, uniqueDef{Columns: []string{name}})
		case "references":
			// The column-level one-member FK: `REFERENCES parent [(col)] [actions]`.
			// parseReferencesClause consumes the REFERENCES keyword itself.
			fk, err := p.parseReferencesClause()
			if err != nil {
				return columnDef{}, err
			}
			fk.Columns = []string{name}
			*foreignKeys = append(*foreignKeys, fk)
		default:
			// PostgreSQL's transformColumnDefinition checks these after the constraint loop
			// (spec/design/generated-columns.md §1).
			if generated != nil {
				if def != nil {
					return columnDef{}, newError(SyntaxError, fmt.Sprintf(
						"both default and generation expression specified for column \"%s\" of table \"%s\"", name, tableName,
					))
				}
				if identity != nil {
					return columnDef{}, newError(SyntaxError, fmt.Sprintf(
						"both identity and generation expression specified for column \"%s\" of table \"%s\"", name, tableName,
					))
				}
			}
			return columnDef{Name: name, TypeName: typeName, TypePos: typePos, TypeMod: typeMod, PrimaryKey: primaryKey, NotNull: notNull, Default: def, Identity: identity, Generated: generated, Collation: collation}, nil
		}
	}
}

// consumeArrayBrackets reads the array type suffix (array.md §1). Shape belongs to the value.
// The SQL-standard ARRAY form allows at most one size and requires it if brackets are present.
func (p *parser) consumeArrayBrackets() (bool, error) {
	standard := p.peekKeyword() == "array"
	if standard {
		p.advance()
	}
	isArray := standard
	for p.peek().Kind == tokLBracket {
		p.advance()
		if standard || p.peek().Kind != tokRBracket {
			if n := p.peek(); n.Kind != tokInt || n.Int > math.MaxInt32 {
				return false, newError(SyntaxError, "expected an integer array bound")
			}
			p.advance()
		}
		if err := p.expect(tokRBracket); err != nil {
			return false, err
		}
		isArray = true
		if standard {
			break
		}
	}
	return isArray, nil
}

const maxTypeModifiers = 32

func (p *parser) typeModArg(name string) (typeModArg, error) {
	if isIdentKind(p.peek().Kind) && !builtinTypeName(name) {
		if p.modifierNames != nil {
			p.modifierNames[p.pos] = true
		}
		return typeModArg{Identifier: p.advance().Word}, nil
	}
	n, err := p.expectSignedTypmodInt(name)
	return typeModArg{Integer: n}, err
}

// parseTypeMod reads the same bounded list for declarations, casts and typed literals.
func (p *parser) parseTypeMod(name string) (*typeMod, error) {
	if p.peek().Kind != tokLParen {
		return nil, nil
	}
	p.advance() // '('
	var tm typeMod
	for {
		arg, err := p.typeModArg(name)
		if err != nil {
			return nil, err
		}
		if len(tm.Args) == maxTypeModifiers {
			return nil, newError(ProgramLimitExceeded, "too many type modifiers (maximum 32)")
		}
		tm.Args = append(tm.Args, arg)
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	return &tm, nil
}

// parseTypeModFor parses the type modifier after baseType: for `interval`, a field qualifier
// (`interval DAY TO SECOND(3)`) or a precision `interval(3)` — PostgreSQL's opt_interval /
// `INTERVAL '(' Iconst ')'`, never both (spec/design/grammar.md §6, interval.md §6.1); for every
// other type the parenthesized modifier. After `timestamp(p)` a trailing `WITH|WITHOUT TIME ZONE`
// (PostgreSQL's `TIMESTAMP '(' Iconst ')' opt_timezone`) renames *baseType to the two-word alias
// (spec/design/grammar.md §14).
func (p *parser) parseTypeModFor(baseType *string) (*typeMod, error) {
	// `char` / `character` without a length is `char(1)` in every type position (bpchar.md §1).
	if *baseType == charKW {
		*baseType = "bpchar"
		tm, err := p.parseTypeMod(*baseType)
		if err != nil {
			return nil, err
		}
		if tm == nil {
			tm = integerTypeMod(1)
		}
		return tm, nil
	}
	if *baseType == "interval" {
		tm, err := p.parseIntervalQualifier()
		if err != nil {
			return nil, err
		}
		if tm != nil {
			return tm, nil
		}
	}
	tm, err := p.parseTypeMod(*baseType)
	if err != nil {
		return nil, err
	}
	if tm != nil && (*baseType == "timestamp" || *baseType == "time") {
		if with, ok := p.consumeTimeZoneSuffix(); ok {
			alias, err := datetimeAlias(*baseType, with)
			if err != nil {
				return nil, err
			}
			*baseType = alias
		}
	}
	return tm, nil
}

// consumeTimeZoneSuffix consumes the bare words `WITH TIME ZONE` (with = true) or `WITHOUT TIME
// ZONE` (with = false) if they are next; ok reports whether it did (spec/design/grammar.md §14).
func (p *parser) consumeTimeZoneSuffix() (with bool, ok bool) {
	switch p.peekKeyword() {
	case "with":
		with = true
	case "without":
		with = false
	default:
		return false, false
	}
	if p.peekKeywordAt(1) != "time" || p.peekKeywordAt(2) != "zone" {
		return false, false
	}
	p.advance() // WITH | WITHOUT
	p.advance() // TIME
	p.advance() // ZONE
	return with, true
}

// atTimestampTimeZone reports whether the cursor is at `TIMESTAMP|TIME WITH|WITHOUT TIME ZONE`
// (four bare words).
func (p *parser) atTimestampTimeZone() bool {
	kw0, kw1 := p.peekKeyword(), p.peekKeywordAt(1)
	return (kw0 == "timestamp" || kw0 == "time") && (kw1 == "with" || kw1 == "without") &&
		p.peekKeywordAt(2) == "time" && p.peekKeywordAt(3) == "zone"
}

// charKW is the internal type-name marker expectTypeName returns for the bare character-type
// keywords (`char`, `character`, `nchar`, `national char[acter]` — spec/design/bpchar.md §1). It holds
// a NUL, which no SQL text can contain (types.md §11), so no identifier can collide with it;
// parseTypeModFor turns it into `bpchar` with the default length 1.
const charKW = "\x00char"

// bpcharName is a type name from expectTypeName at a position that takes no type modifier: the
// character keyword marker becomes the unbounded `bpchar`.
func bpcharName(name string) string {
	if name == charKW {
		return "bpchar"
	}
	return name
}

// peekCharKeyword is the length of the character-type keyword sequence at the cursor (bpchar.md
// §1): `char`, `character` or `nchar` (1), or `national char` / `national character` (2) — bare
// words only; 0 for none.
func (p *parser) peekCharKeyword() int {
	switch p.peekKeyword() {
	case "char", "character", "nchar":
		return 1
	case "national":
		if w := p.peekKeywordAt(1); w == "char" || w == "character" {
			return 2
		}
	}
	return 0
}

// datetimeAlias is the catalog alias `TIMESTAMP|TIME WITH|WITHOUT TIME ZONE` names
// (spec/types/scalars.toml). `TIME WITH TIME ZONE` is timetz, which jed does not implement
// (spec/design/time.md): 0A000.
func datetimeAlias(base string, with bool) (string, error) {
	switch {
	case base == "time" && with:
		return "", errTimetzUnsupported()
	case base == "time":
		return "time without time zone", nil
	case with:
		return "timestamp with time zone", nil
	default:
		return "timestamp without time zone", nil
	}
}

// errTimetzUnsupported is the error for `time with time zone` / `timetz`, which is not a jed type
// (spec/design/time.md — a maintainer decision): 0A000, not the 42704 of an unknown name.
func errTimetzUnsupported() error {
	return newError(FeatureNotSupported, "type time with time zone is not supported")
}

// rejectTimetz rejects the `timetz` type name in a type position (spec/design/time.md).
func rejectTimetz(name string) error {
	if name == "timetz" {
		return errTimetzUnsupported()
	}
	return nil
}

// intervalFieldWord reports whether w is one of the six interval field words.
func intervalFieldWord(w string) bool {
	switch w {
	case "year", "month", "day", "hour", "minute", "second":
		return true
	}
	return false
}

// parseIntervalQualifier parses an interval field qualifier, if the next word starts one: a field
// (YEAR, MONTH, DAY, HOUR, MINUTE, SECOND) or `<field> TO <field>` naming one of the thirteen
// qualifiers (spec/types/datetime_units.toml), with an optional `(p)` after a trailing SECOND. Any
// other TO pairing is 42601. Bare words only — a quoted "day" is not a qualifier.
func (p *parser) parseIntervalQualifier() (*typeMod, error) {
	t := p.peek()
	if t.Kind != tokWord || !intervalFieldWord(t.Word) {
		return nil, nil
	}
	p.advance()
	name := t.Word
	if name != "second" && p.peekKeyword() == "to" {
		p.advance() // TO
		last := p.advance()
		if last.Kind != tokWord || !intervalFieldWord(last.Word) {
			return nil, newError(SyntaxError, fmt.Sprintf("expected an interval field after TO, found %v", last))
		}
		name = name + " to " + last.Word
	}
	q, ok := intervalQualifierByName(name)
	if !ok {
		return nil, newError(SyntaxError, "invalid interval qualifier: "+name)
	}
	tm := &typeMod{IntervalFields: q.code}
	if q.least == "second" && p.peek().Kind == tokLParen {
		p.advance() // '('
		v, err := p.expectTypmodInt()
		if err != nil {
			return nil, err
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		tm.Args = []typeModArg{{Integer: v}}
	}
	return tm, nil
}

func (p *parser) expectTypmodInt() (int64, error) {
	t := p.advance()
	if t.Kind != tokInt {
		return 0, newError(SyntaxError, "expected an integer type modifier")
	}
	if t.Int > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(t.Int), nil
}

// expectSignedTypmodInt is a parenthesized type modifier's argument: an integer with an optional
// leading '-', folded into the constant as PostgreSQL's doNegate does (`numeric(3, -2)` —
// grammar.md §14). Numeric and host types admit negative modifiers. Other built-ins reject them
// at resolve (42601).
func (p *parser) expectSignedTypmodInt(name string) (int64, error) {
	negative := p.peek().Kind == tokMinus
	if negative {
		p.advance()
	}
	// Hosts receive the full signed integer. At the boundary, built-ins
	// keep their own precision and scale validation via expectTypmodInt.
	if t := p.peek(); t.Kind == tokInt && t.Int > math.MaxInt64 && !builtinTypeName(name) {
		p.advance()
		if v, ok := foldInt(t.Int, negative); ok {
			return v, nil
		}
		return 0, newError(NumericValueOutOfRange, "value out of range: type modifier exceeds the maximum signed 64-bit value")
	}
	v, err := p.expectTypmodInt()
	if negative {
		v = -v
	}
	return v, err
}

// parseDropTable parses `DROP TABLE [IF EXISTS] <name> [, …] [CASCADE | RESTRICT]`.
// Existence/dependency are resolved at execution time (42P01 — or a no-op when IF EXISTS is
// present — and 2BP01), not here. A comma list collects several names; the trailing
// CASCADE/RESTRICT keyword sets the FK-dependency mode (RESTRICT is the default)
// (spec/design/grammar.md §13). IF EXISTS is recognized only when the next two keywords are
// exactly IF EXISTS (the two-token lookahead the statement dispatch uses) — a lone `if` is an
// ordinary non-reserved identifier, so `DROP TABLE if` drops a table named `if` (PG-faithful, §1).
func (p *parser) parseDropTable() (*dropTable, error) {
	if err := p.expectKeyword("drop"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("table"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if" && p.peekKeywordAt(1) == "exists"
	if ifExists {
		p.advance() // IF
		p.advance() // EXISTS
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	names := []string{name}
	for p.peek().Kind == tokComma {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	// The trailing dependency mode is optional; RESTRICT is the default (and the only mode the
	// bare form ever had). Anything else after the name list is trailing input (the dispatch's
	// end-of-statement check raises 42601).
	cascade := false
	switch p.peekKeyword() {
	case "cascade":
		p.advance()
		cascade = true
	case "restrict":
		p.advance()
	}
	return &dropTable{Names: names, IfExists: ifExists, Cascade: cascade}, nil
}

// parseCreateIndex parses `CREATE INDEX [IF NOT EXISTS name | name] ON <table> ( col [, col]* )`
// (spec/design/grammar.md §30). The optional name needs one disambiguation because no
// word is reserved: the word after INDEX is the index name UNLESS it is `ON` followed by
// a word and then `(` — that exact three-token shape can only be the unnamed form's
// `ON table (`. Key columns are bare identifiers (no expression/ordered/partial keys this
// slice — a `(`/`ASC`/`DESC` after a key is the natural 42601).
func (p *parser) parseCreateIndex() (*createIndex, error) {
	if err := p.expectKeyword("create"); err != nil {
		return nil, err
	}
	unique := p.peekKeyword() == "unique"
	if unique {
		p.advance()
	}
	if err := p.expectKeyword("index"); err != nil {
		return nil, err
	}
	// `IF NOT EXISTS` (grammar.md §30) is recognized by a two-token lookahead, so a lone `if` stays an
	// ordinary index name (`CREATE INDEX if ON t (a)`). PostgreSQL requires a name after it, so the
	// unnamed lookahead below does not apply: `IF NOT EXISTS ON t (a)` is 42601.
	ifNotExists := false
	if p.peekKeyword() == "if" && p.peekKeywordAt(1) == "not" {
		var err error
		if ifNotExists, err = p.parseIfNotExists(); err != nil {
			return nil, err
		}
	}
	// The unnamed form is `INDEX ON <table> [USING <method>] (` — the word after INDEX is the
	// index name unless it is `ON` followed by a word and then `(` OR `USING` (the three-token
	// lookahead, extended for the optional USING clause — grammar.md §30, gin.md §3).
	unnamed := !ifNotExists && p.peekKeyword() == "on" &&
		isIdentKind(p.peekKindAt(1)) &&
		(p.peekKindAt(2) == tokLParen || p.peekKeywordAt(2) == "using")
	name := ""
	if !unnamed {
		n, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		name = n
	}
	if err := p.expectKeyword("on"); err != nil {
		return nil, err
	}
	// An optional database qualifier `db.table` on the target table (attached-databases.md §3, Slice
	// 1b): build the index ON a table in the named database (`main` / `temp` / a host attachment).
	dbQualifier, table, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	// Optional `USING <method>` between the table name and the column list (PG order — gin.md §3,
	// grammar.md §30). Not reserved (positional); the method is resolved at execution (42704 if
	// unknown), not here.
	using := ""
	if p.peekKeyword() == "using" {
		p.advance()
		m, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		using = m
	}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	var keys []indexKeyElem
	var keyOrders []indexKeyOrderSpec
	for {
		key, err := p.parseIndexElement()
		if err != nil {
			return nil, err
		}
		// An optional operator-class name (PostgreSQL's index_elem opt_qualified_name): any word
		// other than ASC/DESC/NULLS, positional so non-reserved (host-types.md §7.3).
		if t := p.peek(); (t.Kind == tokWord && t.Word != "asc" && t.Word != "desc" && t.Word != "nulls") || t.Kind == tokQuotedIdent {
			op, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			key.Opclass = op
		}
		keys = append(keys, key)
		order, err := p.parseIndexKeyOrder()
		if err != nil {
			return nil, err
		}
		keyOrders = append(keyOrders, order)
		tok := p.advance()
		if tok.Kind == tokComma {
			continue
		}
		if tok.Kind == tokRParen {
			break
		}
		return nil, newError(SyntaxError, fmt.Sprintf("expected ',' or ')', found %v", tok))
	}
	// An optional trailing `WHERE predicate` makes the index PARTIAL (indexes.md §9). `where` is
	// recognized positionally after the closing `)` (non-reserved); its text is captured for the
	// canonical persisted form (like CHECK/DEFAULT).
	var predicate *indexPredicate
	if p.peekKeyword() == "where" {
		p.advance()
		start := p.pos
		expr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		predicate = &indexPredicate{Text: renderTokens(p.tokens[start:p.pos]), Expr: expr}
	}
	return &createIndex{Name: name, IfNotExists: ifNotExists, Table: table, DB: dbQualifier, Keys: keys, Unique: unique, Using: using, Predicate: predicate, KeyOrders: keyOrders}, nil
}

// parseIndexKeyOrder parses the optional `ASC | DESC` then `NULLS FIRST | LAST` after an index key
// element (indexes.md §11, PostgreSQL's opt_asc_desc opt_nulls_order). A bare `NULLS` not followed
// by FIRST / LAST is 42601, as in the query ORDER BY.
func (p *parser) parseIndexKeyOrder() (indexKeyOrderSpec, error) {
	var spec indexKeyOrderSpec
	switch p.peekKeyword() {
	case "asc":
		p.advance()
		f := false
		spec.Desc = &f
	case "desc":
		p.advance()
		t := true
		spec.Desc = &t
	}
	if p.peekKeyword() == "nulls" {
		p.advance()
		switch p.peekKeyword() {
		case "first":
			p.advance()
			t := true
			spec.NullsFirst = &t
		case "last":
			p.advance()
			f := false
			spec.NullsFirst = &f
		default:
			return spec, newError(SyntaxError, "NULLS must be followed by FIRST or LAST")
		}
	}
	return spec, nil
}

// parseIndexElement parses one index_element (grammar.md §30, indexes.md §1): a bare column, a
// bare function call (`lower(email)`), or a parenthesized expression (`(a + b)`). PostgreSQL's
// index_elem: a general operator expression must be parenthesized (a bare `a + b` errors —
// parsePrimary stops before the operator, so the element loop then sees an unexpected token); a
// parenthesized bare column `(a)` normalizes to a column key.
func (p *parser) parseIndexElement() (indexKeyElem, error) {
	switch {
	case p.peek().Kind == tokLParen:
		// `( expr )` — any parenthesized expression.
		p.advance()
		start := p.pos
		expr, err := p.parseExpr()
		if err != nil {
			return indexKeyElem{}, err
		}
		end := p.pos
		if err := p.expect(tokRParen); err != nil {
			return indexKeyElem{}, err
		}
		return p.indexKeyFromExpr(expr, start, end), nil
	case isIdentKind(p.peek().Kind) && p.peekKindAt(1) == tokLParen:
		// A bare function call `f(args)` — parse ONLY the primary, so a trailing operator
		// (`lower(x) + 1`) leaves `+` for the element loop to reject (PG requires parens).
		start := p.pos
		expr, err := p.parsePrimary()
		if err != nil {
			return indexKeyElem{}, err
		}
		end := p.pos
		return p.indexKeyFromExpr(expr, start, end), nil
	default:
		// A bare column name.
		col, err := p.expectIdentifier()
		if err != nil {
			return indexKeyElem{}, err
		}
		return indexKeyElem{Column: col}, nil
	}
}

// indexKeyFromExpr classifies a parsed index-element expression: a bare column reference (`a`,
// `(a)`, `((a))`) becomes a column key (PG-matched), anything else an expression key carrying its
// canonical text (rendered from the captured token span, like CHECK/DEFAULT).
func (p *parser) indexKeyFromExpr(expr exprNode, start, end int) indexKeyElem {
	if expr.Kind == exprColumn {
		return indexKeyElem{Column: expr.Column}
	}
	e := expr
	return indexKeyElem{Expr: &e, Text: renderTokens(p.tokens[start:end])}
}

// parseDropIndex parses `DROP INDEX [IF EXISTS] [db.]<name> [, …] [CASCADE | RESTRICT]`
// (spec/design/grammar.md §30). CASCADE and RESTRICT mean the same: only a constraint depends on an
// index, and that is refused either way. A missing index (42704), a table's name (42809), or an
// unknown database (42P01) is rejected at execution time, not here.
func (p *parser) parseDropIndex() (*dropIndex, error) {
	if err := p.expectKeyword("drop"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("index"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if" && p.peekKeywordAt(1) == "exists"
	if ifExists {
		p.advance() // IF
		p.advance() // EXISTS
	}
	var names []qualifiedName
	for {
		db, name, err := p.parseQualifiedTableName()
		if err != nil {
			return nil, err
		}
		names = append(names, qualifiedName{DB: db, Name: name})
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	switch p.peekKeyword() {
	case "cascade", "restrict":
		p.advance()
	}
	return &dropIndex{Names: names, IfExists: ifExists}, nil
}

// parseCreateType parses `CREATE TYPE <name> AS ( <field> <type> [NOT NULL] [, …] )` — a
// composite (row) type (spec/design/composite.md, grammar.md). At least one field (an empty list
// is a syntax error); each field's type is a bare type name (built-in or a composite), resolved at
// execution (42704 if unknown).
func (p *parser) parseCreateType() (*createType, error) {
	if err := p.expectKeyword("create"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("type"); err != nil {
		return nil, err
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("as"); err != nil {
		return nil, err
	}
	// `AS ENUM ( ['label' [, …]] )` (spec/design/enum.md §1): zero labels is legal.
	if p.peekKeyword() == "enum" {
		p.advance() // ENUM
		if err := p.expect(tokLParen); err != nil {
			return nil, err
		}
		labels := []string{}
		if p.peek().Kind != tokRParen {
			for {
				l, err := p.expectStringLiteral("an enum label")
				if err != nil {
					return nil, err
				}
				labels = append(labels, l)
				if p.peek().Kind != tokComma {
					break
				}
				p.advance() // ,
			}
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		return &createType{Name: name, IsEnum: true, EnumLabels: labels}, nil
	}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	fields, err := p.parseFieldDefList()
	if err != nil {
		return nil, err
	}
	return &createType{Name: name, Fields: fields}, nil
}

// parseParenCheckExpr parses `( expr )` after CHECK, returning the expression and its persisted
// token text.
func (p *parser) parseParenCheckExpr() (exprNode, string, error) {
	if err := p.expect(tokLParen); err != nil {
		return exprNode{}, "", err
	}
	start := p.pos
	expr, err := p.parseExpr()
	if err != nil {
		return exprNode{}, "", err
	}
	text := renderTokens(p.tokens[start:p.pos])
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, "", err
	}
	return expr, text, nil
}

// parseDefaultExprDef parses the expression after DEFAULT with its persisted token text.
func (p *parser) parseDefaultExprDef() (*defaultDef, error) {
	start := p.pos
	expr, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	return &defaultDef{Expr: expr, Text: renderTokens(p.tokens[start:p.pos])}, nil
}

// parseCreateDomain parses `CREATE DOMAIN name [AS] base [COLLATE] [DEFAULT expr] [[CONSTRAINT n]
// NOT NULL | NULL | CHECK (expr)]…` (spec/design/domain.md §1). The options are order-free. NULL
// with NOT NULL and a repeated DEFAULT / COLLATE are 42601, NOT NULL twice 42P17.
func (p *parser) parseCreateDomain() (*createDomain, error) {
	p.advance() // CREATE
	p.advance() // DOMAIN
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	if p.peekKeyword() == "as" {
		p.advance()
	}
	cd := &createDomain{Name: name, TypePos: p.here()}
	typeName, err := p.expectTypeName()
	if err != nil {
		return nil, err
	}
	if cd.TypeMod, err = p.parseTypeModFor(&typeName); err != nil {
		return nil, err
	}
	isArray, err := p.consumeArrayBrackets()
	if err != nil {
		return nil, err
	}
	if isArray {
		typeName += "[]"
	}
	cd.TypeName = typeName
	sawNull := false
	for {
		switch p.peekKeyword() {
		case "collate":
			p.advance()
			if cd.HasColl {
				return nil, newError(SyntaxError, "multiple COLLATE clauses not allowed")
			}
			if cd.Collation, err = p.expectCollationName(); err != nil {
				return nil, err
			}
			cd.HasColl = true
			continue
		case "default":
			p.advance()
			if cd.Default != nil {
				return nil, newError(SyntaxError, "multiple default expressions")
			}
			if cd.Default, err = p.parseDefaultExprDef(); err != nil {
				return nil, err
			}
			continue
		case "constraint", "not", "null", "check":
		default:
			return cd, nil
		}
		cname := ""
		if p.peekKeyword() == "constraint" {
			p.advance()
			if cname, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		}
		switch w := p.peekKeyword(); w {
		case "not":
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return nil, err
			}
			if sawNull {
				return nil, newError(SyntaxError, "conflicting NULL/NOT NULL constraints")
			}
			if cd.NotNull {
				return nil, newError(InvalidObjectDefinition, "redundant NOT NULL constraint definition")
			}
			cd.NotNull, cd.NotNullName = true, cname
		case "null":
			p.advance()
			if cd.NotNull {
				return nil, newError(SyntaxError, "conflicting NULL/NOT NULL constraints")
			}
			sawNull = true
		case "check":
			p.advance()
			expr, text, err := p.parseParenCheckExpr()
			if err != nil {
				return nil, err
			}
			cd.Checks = append(cd.Checks, checkDef{Name: cname, Expr: expr, Text: text})
		default:
			return nil, newError(SyntaxError, fmt.Sprintf("expected NOT NULL, NULL, or CHECK, found \"%s\"", w))
		}
	}
}

// parseAlterDomain parses `ALTER DOMAIN name action` (spec/design/domain.md §5). OWNER TO and SET
// SCHEMA are 0A000.
func (p *parser) parseAlterDomain() (*alterDomain, error) {
	p.advance() // ALTER
	p.advance() // DOMAIN
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	ad := &alterDomain{Name: name}
	unsupported := newError(FeatureNotSupported, "this form of ALTER DOMAIN is not supported")
	switch w := p.peekKeyword(); w {
	case "set":
		p.advance()
		switch p.peekKeyword() {
		case "default":
			p.advance()
			ad.Kind = adSetDefault
			if ad.Default, err = p.parseDefaultExprDef(); err != nil {
				return nil, err
			}
		case "not":
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return nil, err
			}
			ad.Kind = adSetNotNull
		case "schema":
			return nil, unsupported
		default:
			return nil, newError(SyntaxError, "expected DEFAULT or NOT NULL after SET")
		}
	case "drop":
		p.advance()
		switch p.peekKeyword() {
		case "default":
			p.advance()
			ad.Kind = adDropDefault
		case "not":
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return nil, err
			}
			ad.Kind = adDropNotNull
		case "constraint":
			p.advance()
			ad.Kind = adDropConstraint
			if p.peekKeyword() == "if" && p.peekKeywordAt(1) == "exists" {
				p.advance()
				p.advance()
				ad.IfExists = true
			}
			if ad.ConName, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
			if k := p.peekKeyword(); k == "cascade" || k == "restrict" {
				p.advance()
			}
		default:
			return nil, newError(SyntaxError, "expected DEFAULT, NOT NULL, or CONSTRAINT after DROP")
		}
	case "add":
		p.advance()
		cname := ""
		if p.peekKeyword() == "constraint" {
			p.advance()
			if cname, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		}
		switch p.peekKeyword() {
		case "not":
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return nil, err
			}
			ad.Kind, ad.ConName = adAddNotNull, cname
		case "check":
			p.advance()
			expr, text, err := p.parseParenCheckExpr()
			if err != nil {
				return nil, err
			}
			ad.Kind, ad.Check = adAddCheck, checkDef{Name: cname, Expr: expr, Text: text}
		default:
			return nil, newError(SyntaxError, "expected NOT NULL or CHECK after ADD")
		}
		if p.peekKeyword() == "not" && p.peekKeywordAt(1) == "valid" {
			p.advance()
			p.advance()
			ad.NotValid = true
		}
	case "validate":
		p.advance()
		if err := p.expectKeyword("constraint"); err != nil {
			return nil, err
		}
		ad.Kind = adValidateConstraint
		if ad.ConName, err = p.expectIdentifier(); err != nil {
			return nil, err
		}
	case "rename":
		p.advance()
		if p.peekKeyword() == "constraint" {
			p.advance()
			ad.Kind = adRenameConstraint
			if ad.ConName, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
			if err := p.expectKeyword("to"); err != nil {
				return nil, err
			}
			if ad.NewName, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		} else {
			if err := p.expectKeyword("to"); err != nil {
				return nil, err
			}
			ad.Kind = adRenameTo
			if ad.NewName, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		}
	case "owner":
		return nil, unsupported
	default:
		return nil, newError(SyntaxError, fmt.Sprintf("unexpected ALTER DOMAIN action \"%s\"", w))
	}
	return ad, nil
}

// parseDropDomain parses `DROP DOMAIN [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (domain.md §6).
func (p *parser) parseDropDomain() (*dropDomain, error) {
	p.advance() // DROP
	p.advance() // DOMAIN
	dd := &dropDomain{}
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
		dd.IfExists = true
	}
	for {
		n, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		dd.Names = append(dd.Names, n)
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	switch p.peekKeyword() {
	case "restrict":
		p.advance()
	case "cascade":
		p.advance()
		dd.Cascade = true
	}
	return dd, nil
}

// expectStringLiteral consumes a string literal token (an enum label), or fails 42601 naming what.
func (p *parser) expectStringLiteral(what string) (string, error) {
	tok := p.advance()
	if tok.Kind != tokStr {
		return "", newError(SyntaxError, fmt.Sprintf("expected %s, found %v", what, tok))
	}
	return tok.Word, nil
}

// parseAlterType parses `ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'label' [BEFORE | AFTER 'label']`
// (spec/design/enum.md §1.1). The other ALTER TYPE forms — RENAME VALUE, RENAME TO, OWNER TO, SET
// SCHEMA, the composite attribute forms — are 0A000.
func (p *parser) parseAlterType() (*alterType, error) {
	if err := p.expectKeyword("alter"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("type"); err != nil {
		return nil, err
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	if !(p.peekKeyword() == "add" && p.peekKeywordAt(1) == "value") {
		return nil, newError(FeatureNotSupported, "this form of ALTER TYPE is not supported")
	}
	p.advance() // ADD
	p.advance() // VALUE
	at := &alterType{Name: name}
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("not"); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
		at.IfNotExists = true
	}
	if at.Label, err = p.expectStringLiteral("an enum label"); err != nil {
		return nil, err
	}
	if w := p.peekKeyword(); w == "before" || w == "after" {
		p.advance()
		at.HasPosition, at.Before = true, w == "before"
		if at.Neighbor, err = p.expectStringLiteral("an enum label"); err != nil {
			return nil, err
		}
	}
	return at, nil
}

// skipFormatJSON skips an optional `FORMAT JSON [ENCODING …]` clause after a SQL/JSON context item.
func (p *parser) skipFormatJSON() bool {
	if p.peekKeyword() == "format" && p.peekKeywordAt(1) == "json" {
		p.advance() // FORMAT
		p.advance() // JSON
		return true
	}
	return false
}

// jsonEncodingName is the canonical name of a SQL/JSON ENCODING clause's encoding
// (json-sql-functions.md §5.4): UTF8, UTF16, or UTF32, matched case-insensitively as PostgreSQL's
// makeJsonEncoding does. Any other name is 22023.
func jsonEncodingName(name string) (string, error) {
	switch strings.ToLower(name) {
	case "utf8":
		return "UTF8", nil
	case "utf16":
		return "UTF16", nil
	case "utf32":
		return "UTF32", nil
	}
	return "", newError(InvalidParameterValue, "unrecognized JSON encoding: "+name)
}

// parseJSONPassing parses an optional `PASSING value [FORMAT JSON [ENCODING name]] AS name [, …]` clause of a SQL/JSON
// query function or JSON_TABLE (json-sql-functions.md §5.4) → its arguments (nil when absent). The
// name is any identifier, folded like one (`AS X` binds $x; `AS "X"` binds $X).
func (p *parser) parseJSONPassing() ([]jsonPassing, error) {
	if p.peekKeyword() != "passing" {
		return nil, nil
	}
	p.advance() // PASSING
	var passing []jsonPassing
	for {
		expr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		formatJSON := p.skipFormatJSON()
		encoding := ""
		if formatJSON && p.peekKeyword() == "encoding" {
			p.advance() // ENCODING
			enc, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			if encoding, err = jsonEncodingName(enc); err != nil {
				return nil, err
			}
		}
		if err := p.expectKeyword("as"); err != nil {
			return nil, err
		}
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		passing = append(passing, jsonPassing{Expr: expr, FormatJSON: formatJSON, Encoding: encoding, Name: name})
		if p.peek().Kind != tokComma {
			return passing, nil
		}
		p.advance()
	}
}

// parseJSONReturning parses an optional `RETURNING <type> [FORMAT JSON]` clause → the type name
// (resolved later). nil when absent.
func (p *parser) parseJSONReturning() (*string, error) {
	if p.peekKeyword() != "returning" {
		return nil, nil
	}
	p.advance() // RETURNING
	ty, err := p.expectTypeName()
	if err != nil {
		return nil, err
	}
	ty = bpcharName(ty)
	p.skipFormatJSON()
	return &ty, nil
}

// parseJSONBehavior parses one constant SQL/JSON behavior word (`ERROR` / `NULL` / `TRUE` / `FALSE` /
// `UNKNOWN` / `EMPTY [ARRAY|OBJECT]`). `DEFAULT expr` is parsed by parseJSONOnClauses.
func (p *parser) parseJSONBehavior() (jsonOnBehavior, error) {
	switch p.peekKeyword() {
	case "error":
		p.advance()
		return jOBError, nil
	case "null":
		p.advance()
		return jOBNull, nil
	case "true":
		p.advance()
		return jOBTrue, nil
	case "false":
		p.advance()
		return jOBFalse, nil
	case "unknown":
		p.advance()
		return jOBUnknown, nil
	case "empty":
		p.advance()
		switch p.peekKeyword() {
		case "object":
			p.advance()
			return jOBEmptyObject, nil
		case "array":
			p.advance()
			return jOBEmptyArray, nil
		default:
			// bare `EMPTY` defaults to `EMPTY ARRAY` (PostgreSQL).
			return jOBEmptyArray, nil
		}
	case "default":
		return 0, newError(SyntaxError, "invalid ON ERROR behavior: only ERROR, TRUE, FALSE, or UNKNOWN is allowed in ON ERROR for JSON_EXISTS()")
	default:
		return 0, newError(SyntaxError, "expected a SQL/JSON ON ERROR/EMPTY behavior")
	}
}

// parseJSONOnErrorOnly parses JSON_EXISTS's single optional `<behavior> ON ERROR` clause.
func (p *parser) parseJSONOnErrorOnly() (*jsonOnBehavior, error) {
	if p.isJSONBehaviorStart() && p.peekOnClauseIs("error") {
		b, err := p.parseJSONBehavior()
		if err != nil {
			return nil, err
		}
		p.advance() // ON
		p.advance() // ERROR
		return &b, nil
	}
	return nil, nil
}

// parseJSONOnClauses parses the optional `<behavior> ON EMPTY` then `<behavior> ON ERROR` clauses (in
// that order). A behavior is a constant word or `DEFAULT expr` (json-sql-functions.md §5.3); the
// expression ends at the `ON`.
func (p *parser) parseJSONOnClauses() (onEmpty, onError *jsonBehavior, err error) {
	if p.peekKeyword() == "default" {
		b, which, e := p.parseJSONDefaultBehavior()
		if e != nil {
			return nil, nil, e
		}
		if which == "error" {
			return nil, b, nil
		}
		onEmpty = b
	} else if p.isJSONBehaviorStart() && p.peekOnClauseIs("empty") {
		kind, e := p.parseJSONBehavior()
		if e != nil {
			return nil, nil, e
		}
		p.advance() // ON
		p.advance() // EMPTY
		onEmpty = &jsonBehavior{Kind: kind}
	}
	if p.peekKeyword() == "default" {
		b, which, e := p.parseJSONDefaultBehavior()
		if e != nil {
			return nil, nil, e
		}
		if which == "empty" {
			return nil, nil, newError(SyntaxError, "ON EMPTY must come before ON ERROR")
		}
		onError = b
	} else if p.isJSONBehaviorStart() && p.peekOnClauseIs("error") {
		kind, e := p.parseJSONBehavior()
		if e != nil {
			return nil, nil, e
		}
		p.advance() // ON
		p.advance() // ERROR
		onError = &jsonBehavior{Kind: kind}
	}
	return onEmpty, onError, nil
}

// parseJSONDefaultBehavior parses `DEFAULT expr ON EMPTY|ERROR` (the cursor at DEFAULT) → the behavior
// and which clause it answers ("empty" / "error").
func (p *parser) parseJSONDefaultBehavior() (*jsonBehavior, string, error) {
	p.advance() // DEFAULT
	expr, err := p.parseExpr()
	if err != nil {
		return nil, "", err
	}
	if err := p.expectKeyword("on"); err != nil {
		return nil, "", err
	}
	which := p.peekKeyword()
	if which != "empty" && which != "error" {
		return nil, "", newError(SyntaxError, "expected EMPTY or ERROR after ON")
	}
	p.advance()
	return &jsonBehavior{Kind: jOBDefault, Default: &expr}, which, nil
}

// parseJSONWrapperQuotes parses JSON_QUERY's optional `[WITH [COND|UNCOND] [ARRAY] WRAPPER | WITHOUT
// [ARRAY] WRAPPER]` and `[KEEP|OMIT QUOTES [ON SCALAR STRING]]` clauses. Returns the wrapper mode and
// the keep-quotes flag (true = KEEP, the default).
func (p *parser) parseJSONWrapperQuotes() (jsonWrapper, bool, error) {
	wrapper := jWWithout
	switch p.peekKeyword() {
	case "with":
		p.advance() // WITH
		switch p.peekKeyword() {
		case "conditional":
			p.advance()
			wrapper = jWConditional
		case "unconditional":
			p.advance()
			wrapper = jWUnconditional
		default:
			wrapper = jWUnconditional
		}
		if p.peekKeyword() == "array" {
			p.advance()
		}
		if err := p.expectKeyword("wrapper"); err != nil {
			return 0, false, err
		}
	case "without":
		p.advance() // WITHOUT
		if p.peekKeyword() == "array" {
			p.advance()
		}
		if err := p.expectKeyword("wrapper"); err != nil {
			return 0, false, err
		}
	}
	keepQuotes := true
	switch p.peekKeyword() {
	case "keep":
		p.advance()
		if err := p.expectKeyword("quotes"); err != nil {
			return 0, false, err
		}
		p.skipOnScalarString()
	case "omit":
		p.advance()
		if err := p.expectKeyword("quotes"); err != nil {
			return 0, false, err
		}
		p.skipOnScalarString()
		keepQuotes = false
	}
	return wrapper, keepQuotes, nil
}

// skipOnScalarString skips an optional `ON SCALAR STRING` after a QUOTES clause.
func (p *parser) skipOnScalarString() {
	if p.peekKeyword() == "on" && p.peekKeywordAt(1) == "scalar" {
		p.advance() // ON
		p.advance() // SCALAR
		if p.peekKeyword() == "string" {
			p.advance()
		}
	}
}

// isJSONBehaviorStart reports whether the cursor is at a SQL/JSON behavior word
// (ERROR/NULL/TRUE/FALSE/UNKNOWN/EMPTY/DEFAULT).
func (p *parser) isJSONBehaviorStart() bool {
	switch p.peekKeyword() {
	case "error", "null", "true", "false", "unknown", "empty", "default":
		return true
	}
	return false
}

// peekOnClauseIs reports whether the upcoming clause is `… ON <which>` (a one-or-two-token lookahead
// past the behavior — EMPTY may be `EMPTY ARRAY`/`EMPTY OBJECT`, so scan to the `ON`).
func (p *parser) peekOnClauseIs(which string) bool {
	for _, skip := range []int{1, 2} {
		if p.peekKeywordAt(skip) == "on" && p.peekKeywordAt(skip+1) == which {
			return true
		}
	}
	return false
}

// parseFieldDefList parses a `( field type [numeric(p,s)] [[]] [NOT NULL] [, …] )` field-definition
// list — the body shared by `CREATE TYPE … AS (…)` (composite.md) and a FROM-clause **column-
// definition list** `AS t(col type, …)` (C0, json-table.md §1). The caller has consumed the opening
// `(`; this consumes through the matching `)`.
func (p *parser) parseFieldDefList() ([]typeFieldDef, error) {
	var fields []typeFieldDef
	for {
		fname, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		typeName, err := p.expectTypeName()
		if err != nil {
			return nil, err
		}
		typeMod, err := p.parseTypeModFor(&typeName)
		if err != nil {
			return nil, err
		}
		// An array-typed field (`xs i32[]`) — the same `[]` suffix a column type takes
		// (spec/design/array.md §12); the canonical spelling carries the brackets.
		isArray, err := p.consumeArrayBrackets()
		if err != nil {
			return nil, err
		}
		if isArray {
			typeName += "[]"
		}
		notNull := false
		if p.peekKeyword() == "not" {
			p.advance()
			if err := p.expectKeyword("null"); err != nil {
				return nil, err
			}
			notNull = true
		}
		fields = append(fields, typeFieldDef{Name: fname, TypeName: typeName, TypeMod: typeMod, NotNull: notNull})
		tok := p.advance()
		if tok.Kind == tokComma {
			continue
		}
		if tok.Kind == tokRParen {
			break
		}
		return nil, newError(SyntaxError, fmt.Sprintf("expected ',' or ')', found %v", tok))
	}
	return fields, nil
}

// parseDropType parses `DROP TYPE [IF EXISTS] <name> [RESTRICT | CASCADE]`
// (spec/design/composite.md §7). RESTRICT is the default and the only behavior this slice;
// CASCADE is rejected (0A000) at execution. A missing type (42704) and dependents (2BP01) are
// execution-time.
func (p *parser) parseDropType() (*dropType, error) {
	if err := p.expectKeyword("drop"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("type"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if"
	if ifExists {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	// Optional trailing RESTRICT / CASCADE: CASCADE drops the dependent views (views.md §6.1).
	cascade := false
	switch p.peekKeyword() {
	case "restrict":
		p.advance()
	case "cascade":
		p.advance()
		cascade = true
	}
	return &dropType{Name: name, IfExists: ifExists, Cascade: cascade}, nil
}

// parseCreateSequence parses `CREATE SEQUENCE [IF NOT EXISTS] <name> [options]`
// (spec/design/sequences.md). The options are order-free and each at most once (a repeat is
// 42601); option values are signed integer literals. Validation of the resolved option set
// (22023) and the namespace collision (42P07) are execution-time.
func (p *parser) parseCreateSequence() (*createSequence, error) {
	if err := p.expectKeyword("create"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("sequence"); err != nil {
		return nil, err
	}
	ifNotExists, err := p.parseIfNotExists()
	if err != nil {
		return nil, err
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	options, err := p.parseSequenceOptions(false)
	if err != nil {
		return nil, err
	}
	return &createSequence{Name: name, IfNotExists: ifNotExists, Options: options}, nil
}

// parseSequenceOptions parses the order-free sequence-option set (INCREMENT [BY] n,
// MINVALUE/MAXVALUE and their NO forms, START [WITH] n, CACHE c, [NO] CYCLE) shared by CREATE
// SEQUENCE and an IDENTITY column's `( seq_options )` (spec/design/sequences.md §13). When
// parenthesized, the options are wrapped in `( … )` and the loop stops at `)`; each option appears
// at most once (a repeat is 42601 via dupCheck). Validation of the resolved set (22023) is
// execution-time.
func (p *parser) parseSequenceOptions(parenthesized bool) (seqOptions, error) {
	seq, _, err := p.parseSeqOptionsInner(parenthesized, false)
	return seq, err
}

// parseSeqOptionsInner is the shared option loop. When allowRestart (only on ALTER SEQUENCE, never
// parenthesized), `RESTART [[WITH] n]` is also accepted as an interleavable pseudo-option and
// returned separately (nil = absent; &{ToStart:true} = bare RESTART; &{Value:n} = RESTART WITH n);
// RESTART is invalid in CREATE/identity, where it ends the loop like any unrecognized keyword.
func (p *parser) parseSeqOptionsInner(parenthesized, allowRestart bool) (seqOptions, *seqRestart, error) {
	if parenthesized {
		if err := p.expect(tokLParen); err != nil {
			return seqOptions{}, nil, err
		}
	}
	var seq seqOptions
	var restart *seqRestart
	// Order-free option loop: dispatch on the leading keyword, each option at most once.
loop:
	for {
		switch p.peekKeyword() {
		case "restart":
			// Only on ALTER; resets the counter (sequences.md §15). Elsewhere end the loop.
			if !allowRestart {
				break loop
			}
			if err := p.dupCheck(restart != nil, "RESTART"); err != nil {
				return seqOptions{}, nil, err
			}
			p.advance()
			r := &seqRestart{ToStart: true}
			if p.peek().Kind == tokInt || p.peek().Kind == tokMinus || p.peekKeyword() == "with" {
				p.consumeKeyword("with")
				v, err := p.parseSignedIntLiteral()
				if err != nil {
					return seqOptions{}, nil, err
				}
				r = &seqRestart{Value: v}
			}
			restart = r
		default:
			ok, err := p.parseOneSeqOption(&seq)
			if err != nil {
				return seqOptions{}, nil, err
			}
			if !ok {
				break loop
			}
		}
	}
	if parenthesized {
		if err := p.expect(tokRParen); err != nil {
			return seqOptions{}, nil, err
		}
	}
	return seq, restart, nil
}

// parseOneSeqOption parses one order-free sequence option (`sequence_option` in grammar.ebnf) into
// seq, reporting false when the next token starts none. Shared by the CREATE/ALTER SEQUENCE and
// identity `( … )` option loops and by `ALTER TABLE … ALTER COLUMN … SET <sequence_option>`
// (alter.md §2.8).
func (p *parser) parseOneSeqOption(seq *seqOptions) (bool, error) {
	switch p.peekKeyword() {
	case "as":
		// `AS <type>` — the sequence value type (order-free, S5 — sequences.md §14). The raw
		// type name is stored; it is resolved (and a non-integer type rejected 22023) at
		// execution. Inside an IDENTITY column's `( … )` a set DataType is 42601.
		if err := p.dupCheck(seq.DataType != "", "AS"); err != nil {
			return false, err
		}
		p.advance()
		name, err := p.expectTypeName()
		if err != nil {
			return false, err
		}
		seq.DataType = bpcharName(name)
	case "increment":
		if err := p.dupCheck(seq.Increment != nil, "INCREMENT"); err != nil {
			return false, err
		}
		p.advance()
		p.consumeKeyword("by")
		v, err := p.parseSignedIntLiteral()
		if err != nil {
			return false, err
		}
		seq.Increment = &v
	case "minvalue":
		if err := p.dupCheck(seq.MinValue != nil, "MINVALUE"); err != nil {
			return false, err
		}
		p.advance()
		v, err := p.parseSignedIntLiteral()
		if err != nil {
			return false, err
		}
		seq.MinValue = &seqBound{Value: v}
	case "maxvalue":
		if err := p.dupCheck(seq.MaxValue != nil, "MAXVALUE"); err != nil {
			return false, err
		}
		p.advance()
		v, err := p.parseSignedIntLiteral()
		if err != nil {
			return false, err
		}
		seq.MaxValue = &seqBound{Value: v}
	case "start":
		if err := p.dupCheck(seq.Start != nil, "START"); err != nil {
			return false, err
		}
		p.advance()
		p.consumeKeyword("with")
		v, err := p.parseSignedIntLiteral()
		if err != nil {
			return false, err
		}
		seq.Start = &v
	case "cache":
		if err := p.dupCheck(seq.Cache != nil, "CACHE"); err != nil {
			return false, err
		}
		p.advance()
		v, err := p.parseSignedIntLiteral()
		if err != nil {
			return false, err
		}
		seq.Cache = &v
	case "cycle":
		if err := p.dupCheck(seq.Cycle != nil, "CYCLE"); err != nil {
			return false, err
		}
		p.advance()
		t := true
		seq.Cycle = &t
	case "no":
		// `NO MINVALUE` / `NO MAXVALUE` / `NO CYCLE`.
		p.advance()
		switch p.peekKeyword() {
		case "minvalue":
			if err := p.dupCheck(seq.MinValue != nil, "MINVALUE"); err != nil {
				return false, err
			}
			p.advance()
			seq.MinValue = &seqBound{NoValue: true}
		case "maxvalue":
			if err := p.dupCheck(seq.MaxValue != nil, "MAXVALUE"); err != nil {
				return false, err
			}
			p.advance()
			seq.MaxValue = &seqBound{NoValue: true}
		case "cycle":
			if err := p.dupCheck(seq.Cycle != nil, "CYCLE"); err != nil {
				return false, err
			}
			p.advance()
			f := false
			seq.Cycle = &f
		default:
			return false, newError(SyntaxError,
				fmt.Sprintf("expected MINVALUE, MAXVALUE, or CYCLE after NO, found \"%s\"", p.peekKeyword()))
		}
	case "sequence":
		// `SEQUENCE NAME name` — identity options only; the executor rejects it elsewhere (42601,
		// sequences.md §13.1).
		if p.peekKeywordAt(1) != "name" {
			return false, nil
		}
		if err := p.dupCheck(seq.SequenceName != "", "SEQUENCE NAME"); err != nil {
			return false, err
		}
		p.advance()
		p.advance()
		name, err := p.expectIdentifier()
		if err != nil {
			return false, err
		}
		seq.SequenceName = name
	default:
		return false, nil
	}
	return true, nil
}

// parseDropSequence parses `DROP SEQUENCE [IF EXISTS] <name> [, …] [RESTRICT | CASCADE]`
// (sequences.md §1). CASCADE is 0A000 at execution; a missing sequence (42P01) is
// execution-time.
func (p *parser) parseDropSequence() (*dropSequence, error) {
	if err := p.expectKeyword("drop"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("sequence"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if"
	if ifExists {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
	}
	first, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	names := []string{first}
	for p.peek().Kind == tokComma {
		p.advance()
		n, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	cascade := false
	switch p.peekKeyword() {
	case "restrict":
		p.advance()
	case "cascade":
		p.advance()
		cascade = true
	}
	return &dropSequence{Names: names, IfExists: ifExists, Cascade: cascade}, nil
}

// parseAlterTable parses ALTER TABLE's authoritative grammar frame (alter.md §1). Slices 1-5
// execute the complete planned surface other than identity management.
func (p *parser) parseAlterTable() (*alterTable, error) {
	if err := p.expectKeyword("alter"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("table"); err != nil {
		return nil, err
	}
	ifExists := false
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
		ifExists = true
	}
	db, name, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	at := &alterTable{Name: name, DB: db, IfExists: ifExists}
	if p.peekKeyword() == "rename" {
		p.advance()
		switch p.peekKeyword() {
		case "to":
			p.advance()
			at.RenameTable, err = p.expectIdentifier()
		case "constraint":
			p.advance()
			old, e := p.expectIdentifier()
			if e != nil {
				return nil, e
			}
			if e = p.expectKeyword("to"); e != nil {
				return nil, e
			}
			next, e := p.expectIdentifier()
			if e != nil {
				return nil, e
			}
			at.RenameConstraint = &renamePair{Old: old, New: next}
		default:
			if p.peekKeyword() == "column" {
				p.advance()
			}
			old, e := p.expectIdentifier()
			if e != nil {
				return nil, e
			}
			if e = p.expectKeyword("to"); e != nil {
				return nil, e
			}
			next, e := p.expectIdentifier()
			if e != nil {
				return nil, e
			}
			at.RenameColumn = &renamePair{Old: old, New: next}
		}
		if err != nil {
			return nil, err
		}
		return at, nil
	}
	for {
		switch p.peekKeyword() {
		case "add":
			p.advance()
			columnNoise := p.peekKeyword() == "column"
			if columnNoise {
				p.advance()
			}
			ifNotExists := false
			if p.peekKeyword() == "if" {
				p.advance()
				if err := p.expectKeyword("not"); err != nil {
					return nil, err
				}
				if err := p.expectKeyword("exists"); err != nil {
					return nil, err
				}
				ifNotExists = true
			}
			if columnNoise || ifNotExists || !(p.atCheckConstraint() || p.atUniqueTableConstraint() || p.atForeignKeyTableConstraint() || p.atExclusionTableConstraint() || p.atPrimaryKeyTableConstraint()) {
				var checks []checkDef
				var uniques []uniqueDef
				var fks []foreignKeyDef
				col, e := p.parseColumnDef(name, &checks, &uniques, &fks)
				if e != nil {
					return nil, e
				}
				at.Actions = append(at.Actions, alterTableEdit{AddColumn: &alterAddColumn{Column: col, Checks: checks, Uniques: uniques, ForeignKeys: fks, IfNotExists: ifNotExists}})
				if p.peek().Kind != tokComma {
					return at, nil
				}
				p.advance()
				continue
			}
			if p.atPrimaryKeyTableConstraint() {
				if p.peekKeyword() == "constraint" {
					p.advance()
					if _, e := p.expectIdentifier(); e != nil {
						return nil, e
					}
				}
				if e := p.expectKeyword("primary"); e != nil {
					return nil, e
				}
				if e := p.expectKeyword("key"); e != nil {
					return nil, e
				}
				cols, e := p.parsePKColumnList()
				if e != nil {
					return nil, e
				}
				at.Actions = append(at.Actions, alterTableEdit{AddPrimaryKey: cols})
				break
			}
			var add alterConstraintDef
			switch {
			case p.atCheckConstraint():
				v, e := p.parseCheckConstraint()
				if e != nil {
					return nil, e
				}
				add.Check = &v
			case p.atUniqueTableConstraint():
				v, e := p.parseUniqueTableConstraint()
				if e != nil {
					return nil, e
				}
				add.Unique = &v
			case p.atForeignKeyTableConstraint():
				v, e := p.parseForeignKeyTableConstraint()
				if e != nil {
					return nil, e
				}
				add.Foreign = &v
			case p.atExclusionTableConstraint():
				v, e := p.parseExclusionTableConstraint()
				if e != nil {
					return nil, e
				}
				add.Exclude = &v
			default:
				panic("constraint lookahead")
			}
			at.Actions = append(at.Actions, alterTableEdit{Add: &add})
		case "drop":
			p.advance()
			if p.peekKeyword() == "primary" {
				p.advance()
				if err := p.expectKeyword("key"); err != nil {
					return nil, err
				}
				cascade := false
				if p.peekKeyword() == "cascade" {
					p.advance()
					cascade = true
				} else if p.peekKeyword() == "restrict" {
					p.advance()
				}
				at.Actions = append(at.Actions, alterTableEdit{DropPrimaryKey: &alterDropPrimaryKey{Cascade: cascade}})
				break
			}
			constraint := p.peekKeyword() == "constraint"
			if constraint || p.peekKeyword() == "column" {
				p.advance()
			}
			ifExists := false
			if p.peekKeyword() == "if" {
				p.advance()
				if err := p.expectKeyword("exists"); err != nil {
					return nil, err
				}
				ifExists = true
			}
			name, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			cascade := false
			if p.peekKeyword() == "cascade" {
				p.advance()
				cascade = true
			} else if p.peekKeyword() == "restrict" {
				p.advance()
			}
			if constraint {
				at.Actions = append(at.Actions, alterTableEdit{Drop: &dropConstraintDef{Name: name, IfExists: ifExists, Cascade: cascade}})
			} else {
				at.Actions = append(at.Actions, alterTableEdit{DropColumn: &alterDropColumn{Name: name, IfExists: ifExists, Cascade: cascade}})
			}
		default:
			if err := p.expectKeyword("alter"); err != nil {
				return nil, err
			}
			if p.peekKeyword() == "column" {
				p.advance()
			}
			column, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			a := alterColumnAction{Column: column}
			setTarget := p.peekKeywordAt(1)
			isIdentitySet := p.peekKeyword() == "set" && setTarget != "default" && setTarget != "data" && setTarget != "not"
			switch {
			case p.peekKeyword() == "set" && setTarget == "expression":
				// `SET EXPRESSION AS ( expr )` (generated-columns.md §6.3).
				p.advance()
				p.advance()
				if err := p.expectKeyword("as"); err != nil {
					return nil, err
				}
				if err := p.expect(tokLParen); err != nil {
					return nil, err
				}
				start := p.pos
				expr, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				text := renderTokens(p.tokens[start:p.pos])
				if err := p.expect(tokRParen); err != nil {
					return nil, err
				}
				a.Kind = alterSetExpression
				a.Expression = &generatedDef{Expr: expr, Text: text}
			case p.peekKeyword() == "restart" || isIdentitySet:
				// The identity option list (alter.md §2.8): `SET GENERATED …`,
				// `SET <sequence_option>`, `RESTART …`, in any order.
				if err := p.parseAlterIdentityOptions(&a); err != nil {
					return nil, err
				}
			case p.peekKeyword() == "add":
				p.advance()
				if err := p.expectKeyword("generated"); err != nil {
					return nil, err
				}
				always, err := p.parseGeneratedWhen()
				if err != nil {
					return nil, err
				}
				if err := p.expectKeyword("as"); err != nil {
					return nil, err
				}
				if err := p.expectKeyword("identity"); err != nil {
					return nil, err
				}
				var options seqOptions
				if p.peek().Kind == tokLParen {
					options, err = p.parseSequenceOptions(true)
					if err != nil {
						return nil, err
					}
				}
				a.Kind = alterAddIdentity
				a.Identity = &identitySpec{Always: always, Options: options}
			case p.peekKeyword() == "set":
				p.advance()
				if p.peekKeyword() == "default" {
					p.advance()
					start := p.pos
					e, er := p.parseExpr()
					if er != nil {
						return nil, er
					}
					a.Kind = alterSetDefault
					a.Default = &defaultDef{Expr: e, Text: renderTokens(p.tokens[start:p.pos])}
				} else if p.peekKeyword() == "data" {
					p.advance()
					if err := p.expectKeyword("type"); err != nil {
						return nil, err
					}
					if err := p.parseAlterColumnType(&a); err != nil {
						return nil, err
					}
				} else {
					if err := p.expectKeyword("not"); err != nil {
						return nil, err
					}
					if err := p.expectKeyword("null"); err != nil {
						return nil, err
					}
					a.Kind = alterSetNotNull
				}
			case p.peekKeyword() == "drop":
				p.advance()
				if p.peekKeyword() == "default" {
					p.advance()
					a.Kind = alterDropDefault
				} else if p.peekKeyword() == "identity" {
					p.advance()
					a.Kind = alterDropIdentity
					if p.peekKeyword() == "if" {
						p.advance()
						if err := p.expectKeyword("exists"); err != nil {
							return nil, err
						}
						a.IfExists = true
					}
				} else if p.peekKeyword() == "expression" {
					// `DROP EXPRESSION [IF EXISTS]` (generated-columns.md §6.2).
					p.advance()
					a.Kind = alterDropExpression
					if p.peekKeyword() == "if" {
						p.advance()
						if err := p.expectKeyword("exists"); err != nil {
							return nil, err
						}
						a.IfExists = true
					}
				} else {
					if err := p.expectKeyword("not"); err != nil {
						return nil, err
					}
					if err := p.expectKeyword("null"); err != nil {
						return nil, err
					}
					a.Kind = alterDropNotNull
				}
			case p.peekKeyword() == "type":
				p.advance()
				if err := p.parseAlterColumnType(&a); err != nil {
					return nil, err
				}
			default:
				return nil, newError(SyntaxError, "ALTER COLUMN requires SET or DROP")
			}
			at.Actions = append(at.Actions, alterTableEdit{Column: &a})
		}
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	return at, nil
}

// parseGeneratedWhen parses `ALWAYS` (true) or `BY DEFAULT` (false) after `GENERATED`.
func (p *parser) parseGeneratedWhen() (bool, error) {
	switch p.peekKeyword() {
	case "always":
		p.advance()
		return true, nil
	case "by":
		p.advance()
		if err := p.expectKeyword("default"); err != nil {
			return false, err
		}
		return false, nil
	default:
		return false, newError(SyntaxError,
			fmt.Sprintf("expected ALWAYS or BY DEFAULT after GENERATED, found \"%s\"", p.peekKeyword()))
	}
}

// parseAlterIdentityOptions parses the identity alteration list of `ALTER [COLUMN] c` (alter.md
// §2.8, PostgreSQL's alter_identity_column_option_list) into a: one or more of
// `SET GENERATED { ALWAYS | BY DEFAULT }`, `SET <sequence_option>`, and `RESTART [[WITH] n]`,
// order-free, each at most once (42601). `SET AS`, `SET RESTART`, and `SET SEQUENCE NAME` are 42601.
func (p *parser) parseAlterIdentityOptions(a *alterColumnAction) error {
	a.Kind = alterSetIdentity
	for {
		kw := p.peekKeyword()
		next := p.peekKeywordAt(1)
		if kw == "restart" {
			if err := p.dupCheck(a.Restart != nil, "RESTART"); err != nil {
				return err
			}
			p.advance()
			r := &seqRestart{ToStart: true}
			if p.peek().Kind == tokInt || p.peek().Kind == tokMinus || p.peekKeyword() == "with" {
				p.consumeKeyword("with")
				v, err := p.parseSignedIntLiteral()
				if err != nil {
					return err
				}
				r = &seqRestart{Value: v}
			}
			a.Restart = r
			continue
		}
		if kw != "set" || next == "default" || next == "data" || next == "not" {
			return nil
		}
		p.advance()
		switch next {
		case "generated":
			if err := p.dupCheck(a.Generated != nil, "SET GENERATED"); err != nil {
				return err
			}
			p.advance()
			always, err := p.parseGeneratedWhen()
			if err != nil {
				return err
			}
			a.Generated = &always
		case "as", "restart":
			return newError(SyntaxError, fmt.Sprintf("sequence option \"%s\" not supported here", next))
		case "sequence":
			return newError(SyntaxError, "invalid sequence option SEQUENCE NAME")
		default:
			ok, err := p.parseOneSeqOption(&a.SeqOptions)
			if err != nil {
				return err
			}
			if !ok {
				return newError(SyntaxError, fmt.Sprintf("expected an identity option after SET, found \"%s\"", next))
			}
		}
	}
}

func (p *parser) parseAlterColumnType(a *alterColumnAction) error {
	base, err := p.expectTypeName()
	if err != nil {
		return err
	}
	tm, err := p.parseTypeModFor(&base)
	if err != nil {
		return err
	}
	isArray, err := p.consumeArrayBrackets()
	if err != nil {
		return err
	}
	if isArray {
		base += "[]"
	}
	a.Kind, a.TypeName, a.TypeMod = alterSetType, base, tm
	if p.peekKeyword() == "using" {
		p.advance()
		e, err := p.parseExpr()
		if err != nil {
			return err
		}
		a.Using = &e
	}
	return nil
}

// parseAlterSequence parses `ALTER SEQUENCE [IF EXISTS] <name> <action>` (spec/design/sequences.md
// §15). After the name the next keyword dispatches: RENAME → the rename form; OWNED/OWNER/SET →
// 0A000; otherwise the order-free option loop (the CREATE options plus an interleavable RESTART),
// requiring ≥ 1 option (a bare ALTER SEQUENCE s is 42601). AS is parsed into the option set and
// rejected as 0A000 at execution.
func (p *parser) parseAlterSequence() (*alterSequence, error) {
	if err := p.expectKeyword("alter"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("sequence"); err != nil {
		return nil, err
	}
	ifExists := p.peekKeyword() == "if"
	if ifExists {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	switch p.peekKeyword() {
	case "rename":
		p.advance()
		if err := p.expectKeyword("to"); err != nil {
			return nil, err
		}
		newName, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		return &alterSequence{Name: name, IfExists: ifExists, RenameTo: newName}, nil
	case "owned", "owner", "set":
		// The remaining unsupported ALTER actions are 0A000 (not syntax errors).
		return nil, newError(FeatureNotSupported, "this ALTER SEQUENCE action is not supported")
	default:
		options, restart, err := p.parseSeqOptionsInner(false, true)
		if err != nil {
			return nil, err
		}
		// ≥ 1 action required: a bare ALTER SEQUENCE s (no option, no RESTART) is 42601.
		if (options == seqOptions{}) && restart == nil {
			return nil, newError(SyntaxError, "ALTER SEQUENCE requires at least one action")
		}
		return &alterSequence{Name: name, IfExists: ifExists, Options: options, Restart: restart}, nil
	}
}

// parseIfNotExists consumes an optional `IF NOT EXISTS` prefix, reporting whether it was present.
func (p *parser) parseIfNotExists() (bool, error) {
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("not"); err != nil {
			return false, err
		}
		if err := p.expectKeyword("exists"); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// consumeKeyword consumes an optional noise keyword (e.g. the BY in INCREMENT BY, the WITH in
// START WITH) when present.
func (p *parser) consumeKeyword(kw string) {
	if p.peekKeyword() == kw {
		p.advance()
	}
}

// dupCheck reports 42601 when an option appeared twice.
func (p *parser) dupCheck(already bool, opt string) error {
	if already {
		return newError(SyntaxError, fmt.Sprintf("%s specified more than once", opt))
	}
	return nil
}

// parseSignedIntLiteral parses a signed integer literal (`-? INT`) as an i64 — the
// sequence-option value form. The lexer caps an Int magnitude at 2^63, so the only out-of-range
// case is a bare positive 2^63 (22003 — numeric_value_out_of_range); a negated 2^63 is the
// i64 minimum (valid).
func (p *parser) parseSignedIntLiteral() (int64, error) {
	negate := false
	if p.peek().Kind == tokMinus {
		p.advance()
		negate = true
	}
	t := p.advance()
	if t.Kind != tokInt {
		return 0, newError(SyntaxError, fmt.Sprintf("expected an integer, found %v", t))
	}
	v, ok := foldInt(t.Int, negate)
	if !ok {
		return 0, newError(NumericValueOutOfRange, "sequence parameter out of i64 range")
	}
	return v, nil
}

// parseInsert parses `INSERT INTO <table> [( <col> [, <col>]* )] VALUES <row> [, <row>]*`,
// where each <row> is `( <value> [, <value>]* )` and each <value> is a literal or the DEFAULT
// keyword. The optional column list names the target columns; unlisted columns take their
// default. The executor resolves names + type-checks each row and inserts all-or-nothing
// (spec/design/grammar.md §12, constraints.md §2).
func (p *parser) parseInsert() (*insert, error) {
	if err := p.expectKeyword("insert"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("into"); err != nil {
		return nil, err
	}
	tablePos := p.here()
	dbQualifier, table, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	// Optional target alias `AS alias` (spec/design/upsert.md §5). PostgreSQL requires the AS here
	// (no implicit alias), which also keeps a column list / source keyword unambiguous.
	var alias *string
	if p.peekKeyword() == "as" {
		p.advance()
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		alias = &name
	}

	// Optional column list `( col [, col]* )` before VALUES. An empty `()` is rejected (the
	// first expectIdentifier errors 42601 on `)`). A `(` that begins a parenthesized query source
	// (`INSERT INTO t (SELECT …) UNION …` — grammar.md §24) is not a column list.
	var columns []string
	var columnPos []srcPos
	if p.peek().Kind == tokLParen && !p.atInsertParenQuery() {
		p.advance() // '('
		for {
			columnPos = append(columnPos, p.here())
			name, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			columns = append(columns, name)
			switch p.advance().Kind {
			case tokComma:
				continue
			case tokRParen:
			default:
				return nil, newError(SyntaxError, "expected ',' or ')'")
			}
			break
		}
	}

	// Optional `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md §13), after
	// the column list and before the source. OVERRIDING / SYSTEM / USER / VALUE are non-reserved;
	// the clause is unambiguous against a VALUES/SELECT source.
	var overriding *overridingKind
	if p.peekKeyword() == "overriding" {
		p.advance()
		var mode overridingKind
		switch p.peekKeyword() {
		case "system":
			mode = overridingSystem
		case "user":
			mode = overridingUser
		default:
			return nil, newError(SyntaxError,
				fmt.Sprintf("expected SYSTEM or USER after OVERRIDING, found \"%s\"", p.peekKeyword()))
		}
		p.advance()
		if err := p.expectKeyword("value"); err != nil {
			return nil, err
		}
		overriding = &mode
	}

	// The source is DEFAULT VALUES, a query (§24), or a VALUES list. DEFAULT VALUES is the
	// all-columns-omitted form, represented through the existing column-list machinery as one empty
	// row mapped by an empty synthetic list. PostgreSQL does not combine it with a column list or
	// OVERRIDING.
	if p.peekKeyword() == "default" {
		if columns != nil || overriding != nil {
			return nil, newError(SyntaxError, "DEFAULT VALUES cannot be combined with a column list or OVERRIDING")
		}
		p.advance()
		if err := p.expectKeyword("values"); err != nil {
			return nil, err
		}
		onConflict, err := p.parseOnConflict()
		if err != nil {
			return nil, err
		}
		returning, err := p.parseReturning()
		if err != nil {
			return nil, err
		}
		return &insert{Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Columns: []string{}, Rows: [][]insertValue{{}}, OnConflict: onConflict, Returning: returning}, nil
	}
	// A plain VALUES list, possibly parenthesized, is the INSERT VALUES source.
	rows, plain, err := p.parseInsertValuesSource()
	if err != nil {
		return nil, err
	}
	// A query source (§24): a SELECT, a VALUES query, a set operation, a parenthesized query, or a
	// WITH-prefixed query. After the column list a `(` can only begin a query.
	if !plain && (p.isSelectAtIndex(p.pos) || p.isValuesAtIndex(p.pos) || p.atWithClause() ||
		p.peek().Kind == tokLParen) {
		query, err := p.parseInsertQuery()
		if err != nil {
			return nil, err
		}
		onConflict, err := p.parseOnConflict()
		if err != nil {
			return nil, err
		}
		returning, err := p.parseReturning()
		if err != nil {
			return nil, err
		}
		return &insert{Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Columns: columns, ColumnPos: columnPos, Overriding: overriding, Query: &query, OnConflict: onConflict, Returning: returning}, nil
	}

	if !plain {
		// Neither a VALUES list nor a query: the error names the expected VALUES keyword (a VALUES
		// here was already parsed above, so this always fails).
		if err := p.expectKeyword("values"); err != nil {
			return nil, err
		}
		return nil, newError(SyntaxError, "expected VALUES or a query")
	}
	onConflict, err := p.parseOnConflict()
	if err != nil {
		return nil, err
	}
	returning, err := p.parseReturning()
	if err != nil {
		return nil, err
	}
	return &insert{Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Columns: columns, ColumnPos: columnPos, Overriding: overriding, Rows: rows, OnConflict: onConflict, Returning: returning}, nil
}

// parseConflictColumn parses one `ON CONFLICT ( … )` inference element (spec/design/upsert.md §2):
// a key spelled as a CREATE INDEX key element (a column, a bare function call, or a parenthesized
// expression), an optional `COLLATE "name"`, an optional operator-class word (any word other than
// ASC/DESC/NULLS — positional, so non-reserved), then PostgreSQL's ASC/DESC and NULLS FIRST|LAST,
// which are recorded for resolution to reject (42P10).
func (p *parser) parseConflictColumn() (conflictColumn, error) {
	var col conflictColumn
	key, err := p.parseIndexElement()
	if err != nil {
		return col, err
	}
	if key.isExpr() {
		col.Expr = key.Expr
	} else {
		col.Name = key.Column
	}
	if p.peekKeyword() == "collate" {
		p.advance()
		coll, err := p.expectCollationName()
		if err != nil {
			return col, err
		}
		col.Collation = &coll
	}
	if t := p.peek(); (t.Kind == tokWord && t.Word != "asc" && t.Word != "desc" && t.Word != "nulls") || t.Kind == tokQuotedIdent {
		op, err := p.expectIdentifier()
		if err != nil {
			return col, err
		}
		col.Opclass = &op
	}
	if k := p.peekKeyword(); k == "asc" || k == "desc" {
		p.advance()
		col.Ordering = true
	}
	if p.peekKeyword() == "nulls" {
		p.advance()
		if k := p.peekKeyword(); k != "first" && k != "last" {
			return col, newError(SyntaxError, "expected FIRST or LAST after NULLS")
		}
		p.advance()
		col.Nulls = true
	}
	return col, nil
}

// parseOnConflict parses the optional `ON CONFLICT [target] action` clause (UPSERT —
// spec/design/upsert.md), after the source and before RETURNING. ON / CONFLICT / DO / NOTHING /
// CONSTRAINT are not reserved (§3); the clause is recognized by the `ON CONFLICT` two-keyword lead.
func (p *parser) parseOnConflict() (*onConflict, error) {
	if p.peekKeyword() != "on" || p.peekKeywordAt(1) != "conflict" {
		return nil, nil
	}
	p.advance() // ON
	p.advance() // CONFLICT

	// Optional conflict target: a `( col, … )` column list (with an optional `WHERE
	// index_predicate`) or `ON CONSTRAINT name`.
	var target *conflictTarget
	var indexPredicate *exprNode
	if p.peek().Kind == tokLParen {
		p.advance() // '('
		var cols []conflictColumn
		for {
			col, err := p.parseConflictColumn()
			if err != nil {
				return nil, err
			}
			cols = append(cols, col)
			switch p.advance().Kind {
			case tokComma:
				continue
			case tokRParen:
			default:
				return nil, newError(SyntaxError, "expected ',' or ')'")
			}
			break
		}
		pred, err := p.parseOptionalWhere()
		if err != nil {
			return nil, err
		}
		indexPredicate = pred
		target = &conflictTarget{Columns: cols}
	} else if p.peekKeyword() == "on" {
		p.advance() // ON
		if err := p.expectKeyword("constraint"); err != nil {
			return nil, err
		}
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		target = &conflictTarget{IsConstraint: true, Constraint: name}
	}

	// The action: `DO NOTHING` or `DO UPDATE SET assignment [, …] [WHERE …]`.
	if err := p.expectKeyword("do"); err != nil {
		return nil, err
	}
	switch p.peekKeyword() {
	case "nothing":
		p.advance()
		return &onConflict{Target: target, IndexPredicate: indexPredicate, DoUpdate: false}, nil
	case "update":
		p.advance()
		if err := p.expectKeyword("set"); err != nil {
			return nil, err
		}
		assignments, err := p.parseAssignments()
		if err != nil {
			return nil, err
		}
		filter, err := p.parseOptionalWhere()
		if err != nil {
			return nil, err
		}
		return &onConflict{Target: target, IndexPredicate: indexPredicate, DoUpdate: true, Assignments: assignments, Filter: filter}, nil
	default:
		return nil, newError(SyntaxError,
			fmt.Sprintf("expected NOTHING or UPDATE after ON CONFLICT DO, found \"%s\"", p.peekKeyword()))
	}
}

// parseInsertRow parses one parenthesized `( <value> [, <value>]* )` row of an INSERT.
func (p *parser) parseInsertRow() ([]insertValue, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	var values []insertValue
	for {
		v, err := p.parseInsertSlot()
		if err != nil {
			return nil, err
		}
		values = append(values, v)
		switch p.advance().Kind {
		case tokComma:
			continue
		case tokRParen:
		default:
			return nil, newError(SyntaxError, "expected ',' or ')'")
		}
		break
	}
	if len(values) == 0 {
		return nil, newError(SyntaxError, "a VALUES row must have at least one value")
	}
	return values, nil
}

// parseInsertSlot parses one top-level INSERT value slot (spec/design/grammar.md §16). The
// literal-shaped forms (DEFAULT, a literal, $N, a literal-field ROW(...) / ARRAY[...]) keep their
// contextual adaptation to the target column when the slot is exactly that form — the next token
// closes the slot. Anything else (`1 + 1`, `now()`, `CASE …`, `(SELECT …)`, a constructor with an
// expression field) re-parses from the slot's start as a general expression. A non-syntax error
// from the literal form (an out-of-range integer, 22003) is the slot's own error.
func (p *parser) parseInsertSlot() (insertValue, error) {
	pos, depth := p.pos, p.depth
	v, err := p.parseInsertValue()
	if err == nil {
		if k := p.peek().Kind; k == tokComma || k == tokRParen {
			return v, nil
		}
	} else if ee, ok := err.(*EngineError); !ok || ee.State != SyntaxError {
		return insertValue{}, err
	}
	p.pos, p.depth = pos, depth
	e, err := p.parseExpr()
	if err != nil {
		return insertValue{}, err
	}
	return insertValue{IsExpr: true, Expr: &e}, nil
}

// parseInsertValue parses one literal-shaped INSERT value: the DEFAULT keyword (not reserved — §3), a
// ROW(...) composite constructor (spec/design/composite.md §1), a bind parameter ($N, bound at
// execute — spec/design/api.md §5), else a literal.
func (p *parser) parseInsertValue() (insertValue, error) {
	if p.peekKeyword() == "default" {
		p.advance()
		return insertValue{IsDefault: true}, nil
	}
	if p.peekKeyword() == "row" && p.peekKindAt(1) == tokLParen {
		// ROW(field, field, …) — recurse on each field (a literal, a $N, or a nested ROW).
		// Each constructor level is one nesting level (maxExprDepth, cost.md §7).
		if err := p.deepen(); err != nil {
			return insertValue{}, err
		}
		p.advance() // ROW
		if err := p.expect(tokLParen); err != nil {
			return insertValue{}, err
		}
		var fields []insertValue
		if p.peek().Kind != tokRParen {
			for {
				f, err := p.parseInsertValue()
				if err != nil {
					return insertValue{}, err
				}
				fields = append(fields, f)
				tok := p.advance()
				if tok.Kind == tokComma {
					continue
				}
				if tok.Kind == tokRParen {
					break
				}
				return insertValue{}, newError(SyntaxError, fmt.Sprintf("expected ',' or ')', found %v", tok))
			}
		} else {
			p.advance() // the empty ROW() — consume ')'
		}
		p.undeepen()
		return insertValue{IsRow: true, Row: fields}, nil
	}
	if p.peekKeyword() == "array" && p.peekKindAt(1) == tokLBracket {
		// ARRAY[elem, …] — recurse on each element (a literal or a $N).
		if err := p.deepen(); err != nil {
			return insertValue{}, err
		}
		p.advance() // ARRAY
		if err := p.expect(tokLBracket); err != nil {
			return insertValue{}, err
		}
		var elems []insertValue
		if p.peek().Kind != tokRBracket {
			for {
				e, err := p.parseInsertValue()
				if err != nil {
					return insertValue{}, err
				}
				elems = append(elems, e)
				tok := p.advance()
				if tok.Kind == tokComma {
					continue
				}
				if tok.Kind == tokRBracket {
					break
				}
				return insertValue{}, newError(SyntaxError, fmt.Sprintf("expected ',' or ']', found %v", tok))
			}
		} else {
			p.advance() // the empty ARRAY[] — consume ']'
		}
		p.undeepen()
		return insertValue{IsArray: true, Array: elems}, nil
	}
	if p.peek().Kind == tokParam {
		n := p.advance().Int
		return insertValue{IsParam: true, Param: n}, nil
	}
	litPos := p.here()
	lit, err := p.parseLiteral()
	if err != nil {
		return insertValue{}, err
	}
	return insertValue{Lit: lit, LitPos: litPos}, nil
}

// parseLiteral parses a literal value for INSERT: an integer (with an optional leading
// unary minus, folded here), or one of the keywords NULL / TRUE / FALSE
// (spec/grammar/grammar.ebnf `literal`). A slot that is not exactly a literal is a general
// expression (parseInsertSlot).
func (p *parser) parseLiteral() (literal, error) {
	negate := false
	if p.peek().Kind == tokMinus {
		p.advance()
		negate = true
	}
	t := p.advance()
	switch {
	case t.Kind == tokInt:
		return intLiteral(t.Int, negate), nil
	case t.Kind == tokDecimal:
		// A decimal literal carries the unscaled coefficient + scale; the leading unary minus
		// (if any) folds into the sign. Cap checks are at resolve.
		return literal{Kind: literalDecimal, Dec: decimalFromDigitsScale(negate, t.Word, uint32(t.Int))}, nil
	case !negate && t.Kind == tokStr:
		return literal{Kind: literalText, Str: t.Word}, nil
	case !negate && t.Kind == tokWord && t.Word == "null":
		return literal{Kind: literalNull}, nil
	case !negate && t.Kind == tokWord && t.Word == "true":
		return literal{Kind: literalBool, Bool: true}, nil
	case !negate && t.Kind == tokWord && t.Word == "false":
		return literal{Kind: literalBool, Bool: false}, nil
	default:
		return literal{}, newError(SyntaxError, "expected a literal value")
	}
}

// parseSelect parses
// `SELECT <items> FROM <table> [WHERE <predicate>] [ORDER BY <key> [, <key>]*]
// [LIMIT <count>] [OFFSET <count>]`, where <items> is `*` or a comma-separated list of
// column refs / CASTs. LIMIT/OFFSET may appear in either order (§9).
// parseQueryExpr parses a top-level query expression (spec/design/grammar.md §25): one or more
// SELECT cores combined by UNION/INTERSECT/EXCEPT, with an optional trailing ORDER BY/LIMIT/OFFSET
// applying to the whole result. A lone query (no set operator) folds the trailing clauses back onto
// the single Select and is returned as Statement{Select}, leaving the plain-query path untouched;
// otherwise it is Statement{SetOp}.
func (p *parser) parseQueryExpr() (statement, error) {
	node, err := p.parseQueryExprNode()
	if err != nil {
		return statement{}, err
	}
	switch {
	case node.Select != nil:
		return statement{Select: node.Select}, nil
	case node.SetOp != nil:
		return statement{SetOp: node.SetOp}, nil
	default:
		// A parenthesized `(WITH … query)` statement is the top-level WITH query itself
		// (PostgreSQL: the parentheses add nothing — grammar.md §25).
		w := node.With
		return statement{With: &withQuery{Ctes: w.Ctes, Body: cteBody{Query: w.Body}, Recursive: w.Recursive}}, nil
	}
}

// parseQueryExprNode parses a top-level query_expr as a QueryExpr node — a set expression plus an
// optional trailing ORDER BY / LIMIT / OFFSET folded onto it. The shared core of parseQueryExpr
// (which wraps it in a Statement) and a WITH clause's main body. Unlike parseSubquery it opens no
// new nesting level — the body is at the statement top level.
func (p *parser) parseQueryExprNode() (queryExpr, error) {
	node, err := p.parseSetExpr()
	if err != nil {
		return queryExpr{}, err
	}
	// Trailing ORDER BY / LIMIT / OFFSET parse once, onto a scratch Select, then fold onto the
	// outermost node (the lone Select, or the outermost SetOp).
	var trailing selectStmt
	if err := p.parseOrderBy(&trailing); err != nil {
		return queryExpr{}, err
	}
	if err := p.parseLimitOffset(&trailing); err != nil {
		return queryExpr{}, err
	}
	if err := foldTrailing(node, &trailing); err != nil {
		return queryExpr{}, err
	}
	return node, nil
}

// parseWithStatement parses `query_statement ::= with_clause? query_expr` — a top-level query
// prefixed by a WITH clause defining common table expressions (spec/design/cte.md). WITH RECURSIVE
// (spec/design/recursive-cte.md) sets the Recursive flag and lets a CTE reference itself.
// Parenthesized CTE query bodies are subquery_exprs and may carry a nested WITH (cte.md §7); the
// top-level primary is unprefixed, so a bare second WITH remains invalid.
func (p *parser) parseWithStatement() (statement, error) {
	if err := p.expectKeyword("with"); err != nil {
		return statement{}, err
	}
	// `WITH RECURSIVE …` enables self-reference (recursive-cte.md). RECURSIVE in this position is
	// the keyword (PG reserves it), so a CTE may not be named `recursive` — a documented narrowing.
	// The flag governs the whole list; whether a given CTE is *actually* recursive is decided at
	// planning by whether its body references its own name.
	recursive := false
	if p.peekKeyword() == "recursive" {
		p.advance()
		recursive = true
	}
	var ctes []cte
	for {
		cte, err := p.parseCte()
		if err != nil {
			return statement{}, err
		}
		ctes = append(ctes, cte)
		if p.peek().Kind == tokComma {
			p.advance()
		} else {
			break
		}
	}
	// The primary may be a data-modifying statement (spec/design/writable-cte.md): a leading
	// INSERT/UPDATE/DELETE keyword selects it, otherwise an unprefixed query_expr. A data-modifying
	// primary's SELECT is another statement's query, where INTO is not allowed.
	switch p.peekKeyword() {
	case "insert", "update", "delete", "merge":
		p.intoOK, p.intoTop = false, false
	}
	body, err := p.parseCteBody(false)
	if err != nil {
		return statement{}, err
	}
	return statement{With: &withQuery{Ctes: ctes, Body: body, Recursive: recursive}}, nil
}

// parseCteBody parses a cte_body (spec/design/writable-cte.md): a data-modifying
// INSERT/UPDATE/DELETE when one leads, otherwise a query. parenthesized is true for a CTE body
// inside ( … ) (the closing ) is the caller's), false for the WITH primary (it runs to end of
// statement). A parenthesized query body uses subquery_expr and may carry a nested WITH; the
// top-level primary uses an unprefixed query_expr.
func (p *parser) parseCteBody(parenthesized bool) (cteBody, error) {
	switch p.peekKeyword() {
	case "insert", "update", "delete", "merge":
		// A parenthesized data-modifying body counts one nesting level, like parseSubquery does for a
		// parenthesized query body (grammar.md §48); the primary (parenthesized = false) runs at the
		// statement top level and does not.
		if parenthesized {
			if err := p.deepen(); err != nil {
				return cteBody{}, err
			}
		}
		var body cteBody
		var err error
		switch p.peekKeyword() {
		case "insert":
			body.Insert, err = p.parseInsert()
		case "update":
			body.Update, body.Merge, err = p.parseUpdate()
		case "merge":
			body.Merge, err = p.parseMerge()
		default:
			body.Delete, body.Merge, err = p.parseDelete()
		}
		if err != nil {
			return cteBody{}, err
		}
		if parenthesized {
			p.undeepen()
		}
		return body, nil
	default:
		if parenthesized {
			q, err := p.parseSubquery()
			if err != nil {
				return cteBody{}, err
			}
			return cteBody{Query: &q}, nil
		}
		q, err := p.parseQueryExprNode()
		if err != nil {
			return cteBody{}, err
		}
		if err := rejectSecondWith(q); err != nil {
			return cteBody{}, err
		}
		return cteBody{Query: &q}, nil
	}
}

// parseCte parses one common table expression
// `cte ::= identifier ("(" ident ("," ident)* ")")? "AS" ("NOT"? "MATERIALIZED")? "(" query_expr
// ")"` (spec/design/cte.md). The optional column list renames the body's output columns; [NOT]
// MATERIALIZED is the explicit evaluation hint. The body reuses parseSubquery (one nesting level,
// trailing clauses allowed) between its parens.
func (p *parser) parseCte() (cte, error) {
	name, err := p.expectIdentifier()
	if err != nil {
		return cte{}, err
	}
	var columns []string
	if p.peek().Kind == tokLParen {
		p.advance()
		col, err := p.expectIdentifier()
		if err != nil {
			return cte{}, err
		}
		columns = []string{col}
		for p.peek().Kind == tokComma {
			p.advance()
			col, err := p.expectIdentifier()
			if err != nil {
				return cte{}, err
			}
			columns = append(columns, col)
		}
		if err := p.expect(tokRParen); err != nil {
			return cte{}, err
		}
	}
	if err := p.expectKeyword("as"); err != nil {
		return cte{}, err
	}
	var materialized *bool
	switch p.peekKeyword() {
	case "materialized":
		p.advance()
		t := true
		materialized = &t
	case "not":
		if p.peekKeywordAt(1) == "materialized" {
			p.advance()
			p.advance()
			f := false
			materialized = &f
		}
	}
	if err := p.expect(tokLParen); err != nil {
		return cte{}, err
	}
	// A CTE body's SELECT never takes the statement's INTO (create-table-as.md §6).
	intoOK := p.intoOK
	p.intoOK = false
	p.intoNest++
	body, err := p.parseCteBody(true)
	if err != nil {
		return cte{}, err
	}
	p.intoNest--
	p.intoOK = intoOK
	if err := p.expect(tokRParen); err != nil {
		return cte{}, err
	}
	c := cte{Name: name, Columns: columns, Materialized: materialized, Body: body}
	if p.peekKeyword() == "search" {
		s, err := p.parseSearchClause()
		if err != nil {
			return cte{}, err
		}
		c.Search = s
	}
	if p.peekKeyword() == "cycle" {
		cy, err := p.parseCycleClause()
		if err != nil {
			return cte{}, err
		}
		c.Cycle = cy
	}
	return c, nil
}

// parseSearchClause parses `SEARCH { DEPTH | BREADTH } FIRST BY col, … SET seq_col`
// (spec/design/recursive-cte.md §9).
func (p *parser) parseSearchClause() (*searchClause, error) {
	pos := p.here()
	if err := p.expectKeyword("search"); err != nil {
		return nil, err
	}
	var breadth bool
	switch p.peekKeyword() {
	case "depth":
	case "breadth":
		breadth = true
	default:
		return nil, newError(SyntaxError, "expected DEPTH or BREADTH after SEARCH")
	}
	p.advance()
	if err := p.expectKeyword("first"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("by"); err != nil {
		return nil, err
	}
	cols, err := p.parseIdentifierList()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("set"); err != nil {
		return nil, err
	}
	set, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	return &searchClause{BreadthFirst: breadth, Columns: cols, SetColumn: set, Pos: pos}, nil
}

// parseCycleClause parses `CYCLE col, … SET mark_col [TO value DEFAULT default] USING path_col`
// (spec/design/recursive-cte.md §9).
func (p *parser) parseCycleClause() (*cycleClause, error) {
	pos := p.here()
	if err := p.expectKeyword("cycle"); err != nil {
		return nil, err
	}
	cols, err := p.parseIdentifierList()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("set"); err != nil {
		return nil, err
	}
	mark, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	c := &cycleClause{Columns: cols, MarkColumn: mark, Pos: pos}
	if p.peekKeyword() == "to" {
		p.advance()
		v, err := p.parseCycleMarkConstant()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("default"); err != nil {
			return nil, err
		}
		d, err := p.parseCycleMarkConstant()
		if err != nil {
			return nil, err
		}
		c.MarkValue, c.MarkDefault = &v, &d
	}
	if err := p.expectKeyword("using"); err != nil {
		return nil, err
	}
	if c.PathColumn, err = p.expectIdentifier(); err != nil {
		return nil, err
	}
	return c, nil
}

// parseCycleMarkConstant parses a cycle mark constant (PostgreSQL's AexprConst): a number, string,
// TRUE / FALSE / NULL, or a typed string literal (`date '…'`). A sign is not part of a constant, so
// -1 is a syntax error, as in PostgreSQL.
func (p *parser) parseCycleMarkConstant() (exprNode, error) {
	if k := p.peek().Kind; k == tokMinus || k == tokLParen {
		return exprNode{}, newError(SyntaxError, "expected a constant in a CYCLE clause")
	}
	e, err := p.parsePrimary()
	if err != nil {
		return exprNode{}, err
	}
	if e.Kind != exprLiteral && e.Kind != exprTypedLiteral {
		return exprNode{}, newError(SyntaxError, "expected a constant in a CYCLE clause")
	}
	return e, nil
}

// parseIdentifierList parses a comma-separated list of one or more identifiers.
func (p *parser) parseIdentifierList() ([]string, error) {
	first, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	names := []string{first}
	for p.peek().Kind == tokComma {
		p.advance()
		next, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		names = append(names, next)
	}
	return names, nil
}

// parseSubquery parses a parenthesized subquery's inner query_expr (grammar.md §26): a full
// set-expression plus an optional trailing ORDER BY / LIMIT / OFFSET folded onto the node. Mirrors
// parseQueryExpr but yields a QueryExpr (the subquery operand) rather than a Statement. The caller
// has consumed the opening "(" and consumes the closing ")".
func (p *parser) parseSubquery() (queryExpr, error) {
	// A nested scalar subquery / EXISTS / IN (SELECT …) is one query-nesting level deeper; the
	// guard also protects the parser's own stack against `(SELECT (SELECT … ))`.
	if err := p.deepen(); err != nil {
		return queryExpr{}, err
	}
	var node queryExpr
	var err error
	if p.atWithClause() {
		// A leading WITH begins a nested common-table-expression query (spec/design/cte.md §7).
		node, err = p.parseWithQueryExpr()
	} else {
		node, err = p.parseSubqueryInner()
	}
	if err != nil {
		return queryExpr{}, err
	}
	p.undeepen()
	return node, nil
}

// parseSubqueryInner parses the non-WITH body of a subquery: a set-expression plus an optional
// trailing ORDER BY / LIMIT / OFFSET folded onto the node. Split out so a nested WITH's main query
// (parseWithQueryExpr) reuses it.
func (p *parser) parseSubqueryInner() (queryExpr, error) {
	node, err := p.parseSetExpr()
	if err != nil {
		return queryExpr{}, err
	}
	var trailing selectStmt
	if err := p.parseOrderBy(&trailing); err != nil {
		return queryExpr{}, err
	}
	if err := p.parseLimitOffset(&trailing); err != nil {
		return queryExpr{}, err
	}
	if err := foldTrailing(node, &trailing); err != nil {
		return queryExpr{}, err
	}
	return node, nil
}

// parseWithQueryExpr parses a nested `WITH [RECURSIVE] cte (, cte)* query_expr` into a
// QueryExpr{With} (spec/design/cte.md §7). The CTE bodies reuse parseCte (so a CTE body may itself
// nest a WITH); the main query is a WITH-less query_expr. A data-modifying CTE body parses here but
// is rejected at planning (0A000, top-level-only — matching PostgreSQL).
func (p *parser) parseWithQueryExpr() (queryExpr, error) {
	if err := p.expectKeyword("with"); err != nil {
		return queryExpr{}, err
	}
	recursive := false
	if p.peekKeyword() == "recursive" {
		p.advance()
		recursive = true
	}
	var ctes []cte
	for {
		cte, err := p.parseCte()
		if err != nil {
			return queryExpr{}, err
		}
		ctes = append(ctes, cte)
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	body, err := p.parseSubqueryInner()
	if err != nil {
		return queryExpr{}, err
	}
	if err := rejectSecondWith(body); err != nil {
		return queryExpr{}, err
	}
	return queryExpr{With: &withExpr{Ctes: ctes, Recursive: recursive, Body: &body}}, nil
}

// parseSetExpr parses the lower-precedence, left-associative UNION/EXCEPT level. INTERSECT binds
// tighter (parsed inside parseIntersectExpr), so `a UNION b INTERSECT c` becomes
// `a UNION (b INTERSECT c)`.
func (p *parser) parseSetExpr() (queryExpr, error) {
	base := p.depth
	left, err := p.parseIntersectExpr()
	if err != nil {
		return queryExpr{}, err
	}
	for {
		var op setOpKind
		switch p.peekKeyword() {
		case "union":
			op = setOpUnion
		case "except":
			op = setOpExcept
		default:
			p.depth = base
			return left, nil
		}
		if err := p.deepen(); err != nil { // each chained UNION/EXCEPT is one more set-op level
			return queryExpr{}, err
		}
		p.advance() // UNION | EXCEPT
		all := p.parseSetOpQuantifier()
		right, err := p.parseIntersectExpr()
		if err != nil {
			return queryExpr{}, err
		}
		left = queryExpr{SetOp: &setOp{Op: op, All: all, Lhs: left, Rhs: right}}
	}
}

// parseIntersectExpr parses the higher-precedence, left-associative INTERSECT level.
func (p *parser) parseIntersectExpr() (queryExpr, error) {
	base := p.depth
	left, err := p.parseSetOperand()
	if err != nil {
		return queryExpr{}, err
	}
	for p.peekKeyword() == "intersect" {
		if err := p.deepen(); err != nil { // each chained INTERSECT is one more set-op level
			return queryExpr{}, err
		}
		p.advance() // INTERSECT
		all := p.parseSetOpQuantifier()
		right, err := p.parseSetOperand()
		if err != nil {
			return queryExpr{}, err
		}
		left = queryExpr{SetOp: &setOp{Op: setOpIntersect, All: all, Lhs: left, Rhs: right}}
	}
	p.depth = base
	return left, nil
}

// parseSetOperand parses a set-operation operand (grammar.md §25): a select_core, a VALUES list, or a
// parenthesized query — a full subquery_expr (its own WITH, set operations, and trailing ORDER
// BY/LIMIT/OFFSET) between `(` and `)`, one nesting level deeper. In operand position a `(` can only
// begin a query, so no lookahead is needed. A VALUES operand is the query `SELECT * FROM (VALUES …)`
// over a *VALUES* relation (valuesQuery), so its columns are column1, column2, … and a trailing ORDER
// BY folds onto it like a SELECT's.
func (p *parser) parseSetOperand() (queryExpr, error) {
	if p.peek().Kind == tokLParen {
		p.advance()
		q, err := p.parseSubquery()
		if err != nil {
			return queryExpr{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return queryExpr{}, err
		}
		return q, nil
	}
	if p.peekKeyword() == "values" {
		// A VALUES operand is no SELECT, so a later arm cannot take the statement's INTO.
		p.intoOK = false
		rows, err := p.parseValuesBody()
		if err != nil {
			return queryExpr{}, err
		}
		return valuesQuery(rows, &selectStmt{}), nil
	}
	core, err := p.parseSelectCore()
	if err != nil {
		return queryExpr{}, err
	}
	return queryExpr{Select: core}, nil
}

// parseSetOpQuantifier consumes the optional ALL (multiset) or DISTINCT (explicit default)
// quantifier after a set operator, returning whether ALL was given.
func (p *parser) parseSetOpQuantifier() bool {
	switch p.peekKeyword() {
	case "all":
		p.advance()
		return true
	case "distinct":
		p.advance()
		return false
	default:
		return false
	}
}

// parseInsertValuesSource parses the plain VALUES source of an INSERT (grammar.md §12/§24): `VALUES
// row [, row]*`, optionally wrapped in any number of parentheses (`INSERT INTO t (VALUES …)` is the
// same source — PostgreSQL), whose slots take DEFAULT and adapt to their target columns. It is that
// source only when the list stands alone: a set operator or a trailing ORDER BY / LIMIT / OFFSET
// after it (inside or outside the parentheses) makes the whole source a query whose operand is a
// VALUES query, so this rewinds and returns ok=false for parseInsertQuery. ok=false too when no
// VALUES list begins here. Each parenthesis is one nesting level, as for a query.
func (p *parser) parseInsertValuesSource() ([][]insertValue, bool, error) {
	start, depth, furthest := p.pos, p.depth, p.furthest
	parens := 0
	for p.peekKindAt(parens) == tokLParen {
		parens++
	}
	if p.peekKeywordAt(parens) != "values" {
		return nil, false, nil
	}
	for i := 0; i < parens; i++ {
		p.advance() // '('
		if err := p.deepen(); err != nil {
			return nil, false, err
		}
	}
	if err := p.expectKeyword("values"); err != nil {
		return nil, false, err
	}
	var rows [][]insertValue
	for {
		row, err := p.parseInsertRow()
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, row)
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	// A set operator or ORDER/LIMIT/OFFSET (a query-follow token other than `)`) after the list or
	// after one of its closing parentheses makes it a query operand.
	continuesQuery := func() bool { return p.isQueryFollowAtIndex(p.pos) && p.peek().Kind != tokRParen }
	plain := true
	for i := 0; i < parens; i++ {
		if continuesQuery() {
			plain = false
			break
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, false, err
		}
	}
	if plain && !continuesQuery() {
		p.depth = depth
		return rows, true, nil
	}
	// Rewind, forgetting what the abandoned parse examined so a later error is positioned by the
	// re-parse (error-fields.md §10.3).
	p.pos = start
	p.depth = depth
	p.furthest = furthest
	return nil, false, nil
}

// atInsertParenQuery reports whether the `(` at the current position begins a parenthesized query
// source rather than an INSERT column list (grammar.md §24). A column list holds only identifiers,
// so the `(` begins a query when it is followed by another `(`, by a WITH clause, or by a bare
// SELECT that is not itself a listed column name (`(select)` / `(select, b)` stay column lists —
// keywords are not reserved, §3). A §8 cross-core surface.
func (p *parser) atInsertParenQuery() bool {
	switch {
	case p.peekKindAt(1) == tokLParen:
		return true
	case p.isWithClauseAtOffset(1), p.isValuesAtIndex(p.pos + 1):
		return true
	case p.isSelectAtIndex(p.pos + 1):
		next := p.peekKindAt(2)
		return next != tokComma && next != tokRParen
	}
	return false
}

// parseInsertQuery parses an INSERT's query source (grammar.md §24): a subquery_expr at the
// statement top level — a WITH-prefixed query, or a set expression (whose operands may be
// parenthesized queries) with an optional trailing ORDER BY / LIMIT / OFFSET folded onto it. A lone
// SELECT folds back to a queryExpr{Select}, exactly the pre-set-operations source.
func (p *parser) parseInsertQuery() (queryExpr, error) {
	if p.atWithClause() {
		return p.parseWithQueryExpr()
	}
	return p.parseQueryExprNode()
}

// parseSelectCore parses a SELECT without a trailing ORDER BY/LIMIT/OFFSET — the operand form of a
// set operation (spec/design/grammar.md §25). The returned Select has no OrderBy/Limit/Offset set.
// The FROM clause is optional: with no `from` keyword the SELECT is FROM-less — one virtual
// zero-column row (spec/design/grammar.md §34).
func (p *parser) parseSelectCore() (*selectStmt, error) {
	if err := p.expectKeyword("select"); err != nil {
		return nil, err
	}

	// DISTINCT is not reserved (a column may be named `distinct`), and it is the only
	// modifier before the select list, so it takes a two-token lookahead: the leading
	// `DISTINCT` is the modifier iff the next token is neither FROM nor end-of-input —
	// otherwise the word is a column named `distinct` (spec/design/grammar.md §11). This
	// rule must be byte-identical across cores.
	distinct := false
	if p.peekKeyword() == "distinct" {
		next := p.tokens[p.pos+1]
		modifier := next.Kind != tokEof && !(next.Kind == tokWord && next.Word == "from")
		if modifier {
			p.advance()
			distinct = true
		}
	}
	// DISTINCT ON (k, …): the word `on` directly followed by `(` (grammar.md §11.1); any other `on`
	// is the first select item.
	var distinctOn []orderKey
	if distinct && p.peekKeyword() == "on" && p.tokens[p.pos+1].Kind == tokLParen {
		p.advance()
		p.advance()
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			distinctOn = append(distinctOn, classifyOrderKey(expr, "", false, false, true))
			if p.peek().Kind == tokComma {
				p.advance()
				continue
			}
			break
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}

	// Only the statement's leftmost SELECT may take an INTO (create-table-as.md §6), so this one owns
	// it and every SELECT nested in its clauses does not.
	owner := p.intoOK
	p.intoOK = false
	p.intoNest++
	items, err := p.parseSelectItems()
	if err != nil {
		return nil, err
	}
	if p.peekKeyword() == "into" {
		if err := p.parseSelectInto(owner); err != nil {
			return nil, err
		}
	}
	var from *tableRef
	var joins []joinClause
	if p.peekKeyword() == "from" {
		p.advance() // FROM
		f, j, err := p.parseFromClause()
		if err != nil {
			return nil, err
		}
		from, joins = &f, j
	}

	sel := &selectStmt{Distinct: distinct, DistinctOn: distinctOn, Items: items, From: from, Joins: joins}

	filter, err := p.parseOptionalWhere()
	if err != nil {
		return nil, err
	}
	sel.Filter = filter

	if err := p.parseGroupBy(sel); err != nil {
		return nil, err
	}

	if err := p.parseHaving(sel); err != nil {
		return nil, err
	}

	// WINDOW name AS ( definition ) (, …) — named windows referenced by OVER name (window.md §5).
	if err := p.parseWindowClause(sel); err != nil {
		return nil, err
	}
	p.intoNest--

	return sel, nil
}

// parseWindowClause parses `window_clause ::= "WINDOW" identifier "AS" "(" window_definition ")"
// ("," …)*` (window.md §5) into sel.Windows. Each entry is a full window definition (which may
// extend an earlier entry via a leading base-window name — §5). Empty when no WINDOW keyword is
// present. WINDOW is non-reserved. Each definition reuses parseWindowDefinition with the inline OVER.
func (p *parser) parseWindowClause(sel *selectStmt) error {
	if p.peekKeyword() != "window" {
		return nil
	}
	p.advance()
	for {
		name, err := p.expectIdentifier()
		if err != nil {
			return err
		}
		if err := p.expectKeyword("as"); err != nil {
			return err
		}
		if err := p.expect(tokLParen); err != nil {
			return err
		}
		def, err := p.parseWindowDefinition()
		if err != nil {
			return err
		}
		if err := p.expect(tokRParen); err != nil {
			return err
		}
		sel.Windows = append(sel.Windows, namedWindow{Name: name, Def: def})
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	return nil
}

// parseWindowDefinition parses a window definition body `[base] [PARTITION BY …] [ORDER BY …]
// [frame]` between the already-consumed `(` and the closing `)` (spec/design/window.md §3, §5).
// The optional leading base-window name (a bareword that is not a clause-introducing keyword) marks
// a definition that extends a named window — the resolver merges it in (§5). Used by both the
// inline `OVER ( … )` and the `WINDOW name AS ( … )` clause so the two spellings parse identically.
func (p *parser) parseWindowDefinition() (windowDef, error) {
	base := p.parseOptBaseWindowName()
	var partition []exprNode
	if p.peekKeyword() == "partition" {
		p.advance()
		if err := p.expectKeyword("by"); err != nil {
			return windowDef{}, err
		}
		// A PARTITION BY key is a general expression (`PARTITION BY a + b`), not just a column
		// (spec/design/window.md §5.1). A bare column resolves to its slot directly; a compound
		// expression is materialized into a synthetic window-key column before the window stage.
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return windowDef{}, err
			}
			partition = append(partition, expr)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
	}
	order, err := p.parseWindowOrderBy()
	if err != nil {
		return windowDef{}, err
	}
	frame, err := p.parseWindowFrame()
	if err != nil {
		return windowDef{}, err
	}
	return windowDef{Base: base, Partition: partition, Order: order, Frame: frame}, nil
}

// parseOptBaseWindowName returns the optional leading base-window name of a window definition
// (spec/design/window.md §5). Present when the next token is a quoted identifier, or a bareword that
// is not a clause-introducing keyword (PARTITION/ORDER/ROWS/RANGE/GROUPS) — those start the
// definition's own clauses, so an unquoted occurrence is the keyword, never a base name (matching
// PostgreSQL; a window named like a keyword must be quoted).
func (p *parser) parseOptBaseWindowName() string {
	t := p.peek()
	if t.Kind == tokQuotedIdent {
		// A quoted name is never a keyword (grammar.md §3).
		p.advance()
		return t.Word
	}
	if t.Kind != tokWord {
		return ""
	}
	switch t.Word {
	case "partition", "order", "rows", "range", "groups":
		return ""
	}
	p.advance()
	return t.Word
}

// parseFromClause parses `from_clause ::= table_ref join_clause*` (grammar.md §15): the first
// table reference followed by a left-deep chain of zero or more joins. The join keywords are
// not reserved (§3); the loop recognizes a join only by a leading join keyword, so any other
// trailing word ends the FROM clause.
func (p *parser) parseFromClause() (tableRef, []joinClause, error) {
	from, err := p.parseTableRef()
	if err != nil {
		return tableRef{}, nil, err
	}
	// A leading unaliased parenthesized join is the same left-deep chain without its parentheses.
	from, joins := spliceLeadingGroup(from, nil)
	// segment is where the current comma item's Comma join sits in joins (-1 for the first item).
	segment := -1
	for {
		for {
			j, ok, err := p.parseJoinClause()
			if err != nil {
				return tableRef{}, nil, err
			}
			if !ok {
				break
			}
			joins = append(joins, j)
		}
		if segment >= 0 {
			joins = groupOuterJoinItem(joins, segment)
		}
		// Comma-FROM (grammar.md §15): `FROM a, b` is an implicit CROSS JOIN. The comma separates
		// top-level FROM items, each its own join sub-chain; it binds LOOSER than JOIN, so the new
		// item begins a fresh ON-resolution segment (recorded by Comma: true). The inner loop then
		// picks up any joins of the new item (`a, b JOIN c ON …`) before the next comma.
		if p.peek().Kind == tokComma {
			p.advance()
			table, err := p.parseTableRef()
			if err != nil {
				return tableRef{}, nil, err
			}
			// An unaliased parenthesized join after a comma starts the new segment the same way.
			table, groupJoins := spliceLeadingGroup(table, nil)
			segment = len(joins)
			joins = append(joins, joinClause{Kind: joinCross, Table: table, Comma: true})
			joins = append(joins, groupJoins...)
			continue
		}
		break
	}
	return from, joins, nil
}

// spliceLeadingGroup removes the parentheses from an unaliased parenthesized join that BEGINS a
// left-deep chain (spec/design/grammar.md §15): `(a JOIN b ON p) JOIN c ON q` is exactly
// `a JOIN b ON p JOIN c ON q`, the same join tree with the same ON scopes, so the group's chain
// becomes the chain's prefix and joins follow it. Any other item is returned unchanged.
func spliceLeadingGroup(item tableRef, joins []joinClause) (tableRef, []joinClause) {
	if item.Alias != nil || item.Subquery == nil || item.Subquery.Select == nil || !item.Subquery.Select.JoinGroup {
		return item, joins
	}
	group := item.Subquery.Select
	return *group.From, append(append([]joinClause(nil), group.Joins...), joins...)
}

// parseJoinGroup parses the inside of a parenthesized join `"(" table_ref join_clause+ ")"`
// (spec/design/grammar.md §15) after its `(`, stopping before the `)`. The group may not contain a
// comma, and must contain at least one join (`FROM (a)` is 42601, as in PostgreSQL). Its body is a
// `SELECT *` over the chain; the caller marks it JoinGroup when no alias follows.
func (p *parser) parseJoinGroup() (queryExpr, error) {
	if err := p.deepen(); err != nil {
		return queryExpr{}, err
	}
	first, err := p.parseTableRef()
	if err != nil {
		return queryExpr{}, err
	}
	from, joins := spliceLeadingGroup(first, nil)
	for {
		j, ok, err := p.parseJoinClause()
		if err != nil {
			return queryExpr{}, err
		}
		if !ok {
			break
		}
		joins = append(joins, j)
	}
	// `((a JOIN b ON p))` is a join (the inner group's chain); `(a)` is not.
	if len(joins) == 0 {
		return queryExpr{}, newError(SyntaxError,
			"a parenthesized FROM item must be a subquery, a VALUES list, or a join")
	}
	p.undeepen()
	return joinGroupBody(from, joins), nil
}

// joinGroupBody is the body of a parenthesized join (grammar.md §15): a `SELECT *` over its chain.
// Unaliased, the caller marks it JoinGroup.
func joinGroupBody(from tableRef, joins []joinClause) queryExpr {
	return queryExpr{Select: &selectStmt{Items: selectItems{All: true}, From: &from, Joins: joins, ParenJoin: true}}
}

// groupOuterJoinItem makes a later comma item whose chain holds a RIGHT or FULL join the unaliased
// parenthesized join it is (grammar.md §15): `FROM t, a RIGHT JOIN b ON p` is
// `FROM t, (a RIGHT JOIN b ON p)`. Flattened into the left-deep chain, `(t × a) RIGHT JOIN b` would
// keep an unmatched b row once rather than once per t row. seg indexes the item's Comma join; the
// joins after it are its chain. An item of only inner and LEFT joins stays flattened — the same rows
// either way.
func groupOuterJoinItem(joins []joinClause, seg int) []joinClause {
	outer := false
	for _, j := range joins[seg+1:] {
		outer = outer || j.Kind == joinRight || j.Kind == joinFull
	}
	if !outer {
		return joins
	}
	head := joins[seg]
	body := joinGroupBody(head.Table, slices.Clone(joins[seg+1:]))
	body.Select.JoinGroup = true
	head.Table = tableRef{Subquery: &body}
	return append(joins[:seg], head)
}

// parseTableRef parses `table_ref ::= derived_table derived_alias? | joined_group derived_alias? |
// table_function table_function_alias? | qualified_table ("AS"? identifier)?` (grammar.md
// §15/§35/§42). A `(` at the START of a table_ref, when SELECT/WITH/VALUES follows, begins a DERIVED
// TABLE — a parenthesized subquery used as a relation (§42); any other leading `(` begins a
// PARENTHESIZED JOIN `(a JOIN b ON …)` (§15). Otherwise it is a base table name
// OR a set-returning function call, a `(` immediately after the leading identifier marking the
// function form; the resolver owns arity/type errors. The alias logic is shared: an explicit AS
// takes the next identifier unconditionally; an implicit alias is taken only when the next token is
// a word that is NOT a clause/join keyword. The stop-keyword set is a §8 surface.
func (p *parser) parseTableRef() (tableRef, error) {
	// An optional leading LATERAL (grammar.md §44) marks a derived table / table function as
	// correlated to the EARLIER FROM relations. LATERAL is non-reserved (§3), so it is the keyword
	// only when a derived table `(` or a function call `name(` follows (a two-token lookahead) —
	// otherwise it is an ordinary identifier (e.g. a table named `lateral`). A table function is
	// implicitly lateral regardless, so the keyword is redundant (but accepted) there.
	lateral := p.peekKeyword() == "lateral" &&
		(p.peekKindAt(1) == tokLParen ||
			(isIdentKind(p.peekKindAt(1)) && p.peekKindAt(2) == tokLParen))
	if lateral {
		p.advance()
	}
	if p.peek().Kind == tokLParen {
		tr, err := p.parseDerivedTable(lateral)
		if err != nil {
			return tableRef{}, err
		}
		tr.Lateral = lateral
		return tr, nil
	}
	// `JSON_TABLE(ctx, path [AS n] COLUMNS (…))` — a table source (json-table.md §3, T1), recognized
	// by the keyword followed by `(`.
	if p.peekKeyword() == "json_table" && p.peekKindAt(1) == tokLParen {
		return p.parseJsonTable()
	}
	namePos := p.pos
	src := p.here()
	var args []*exprNode
	isFunc := false
	var name string
	if p.peekKeyword() == "trim" && p.peekKindAt(1) == tokLParen {
		// `trim(…)` stands for a `btrim` / `ltrim` / `rtrim` call (grammar.md §67).
		call, err := p.parseTrimForm()
		if err != nil {
			return tableRef{}, err
		}
		name, args, isFunc = call.FuncCall.Name, call.FuncCall.Args, true
	} else {
		n, err := p.expectIdentifier()
		if err != nil {
			return tableRef{}, err
		}
		name = n
	}
	// An optional DATABASE qualifier `db "." table` (attached-databases.md §3): a `.` after the first
	// identifier makes it the database qualifier and the next identifier the table name. A qualified
	// name is a BASE TABLE only — never a set-returning function (no cross-database SRF) — so the
	// function `(` branch below is guarded off when a qualifier is present.
	var dbQualifier *string
	if !isFunc && p.peek().Kind == tokDot {
		p.advance() // .
		namePos = p.pos
		tbl, err := p.expectIdentifier()
		if err != nil {
			return tableRef{}, err
		}
		q := name
		dbQualifier = &q
		name = tbl
	}
	// A `(` right after the name = a set-returning function call (no `DISTINCT`; `name(*)` parses, as
	// PostgreSQL's does, and is the resolver's 42883 or 42809). An argument may be named
	// (`name => value`, grammar.md §17); argNames is nil when every argument is positional.
	var argNames []*string
	star := false
	if !isFunc && p.peek().Kind == tokLParen {
		if dbQualifier != nil {
			return tableRef{}, newError(SyntaxError, "a database-qualified name cannot be a function call")
		}
		isFunc = true
		p.advance()
		var names []*string
		anyNamed := false
		if p.peek().Kind == tokStar && p.peekKindAt(1) == tokRParen {
			p.advance()
			star = true
		}
		for len(args) != 0 || p.peek().Kind != tokRParen {
			var argName *string
			if isIdentKind(p.peek().Kind) && p.peekKindAt(1) == tokFatArrow {
				nm, err := p.expectIdentifier()
				if err != nil {
					return tableRef{}, err
				}
				if err := p.expect(tokFatArrow); err != nil {
					return tableRef{}, err
				}
				anyNamed = true
				argName = &nm
			} else if anyNamed {
				// A positional argument may not follow a named one (PostgreSQL, 42601).
				return tableRef{}, newError(SyntaxError, "positional argument cannot follow named argument")
			}
			arg, err := p.parseExpr()
			if err != nil {
				return tableRef{}, err
			}
			args = append(args, &arg)
			names = append(names, argName)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return tableRef{}, err
		}
		if anyNamed {
			argNames = names
		}
	}
	var alias *string
	var aliasPos tokPos
	// `AS (c type, …)` — a table function's column-definition list without a relation alias
	// (PostgreSQL's func_alias_clause); the relation keeps the function's name.
	var bareDefs []typeFieldDef
	if p.peekKeyword() == "as" && isFunc && p.peekKindAt(1) == tokLParen {
		p.advance() // AS
		p.advance() // (
		defs, err := p.parseFieldDefList()
		if err != nil {
			return tableRef{}, err
		}
		bareDefs = defs
	} else if p.peekKeyword() == "as" {
		p.advance()
		aliasPos = tokPos(p.pos)
		a, err := p.expectIdentifier()
		if err != nil {
			return tableRef{}, err
		}
		alias = &a
	} else if t := p.peek(); t.Kind == tokQuotedIdent || (t.Kind == tokWord && !isTableRefStopKeyword(t.Word)) {
		a := t.Word
		aliasPos = tokPos(p.pos)
		p.advance()
		alias = &a
	}
	// A `(` after an alias is a column alias list. On a base table (or view) it is the rename-only
	// list `AS x(p, q)` (grammar.md §15). On a table function it is either the rename-only list
	// `AS g(c1, …)` (§35) or the typed column-definition list `AS g(c type, …)` used by
	// record-returning functions (C0, json-table.md §1).
	var columnAliases []string
	columnDefs := bareDefs
	var listOpen, listClose tokPos
	if alias != nil && p.peek().Kind == tokLParen && !isFunc {
		listOpen = tokPos(p.pos)
		p.advance() // (
		for {
			column, err := p.expectIdentifier()
			if err != nil {
				return tableRef{}, err
			}
			columnAliases = append(columnAliases, column)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		listClose = tokPos(p.pos)
		if err := p.expect(tokRParen); err != nil {
			return tableRef{}, err
		}
	} else if alias != nil && p.peek().Kind == tokLParen {
		// Disambiguate: a col-def list has `name type`; a rename list has `name ,`/`name )`. With the
		// cursor still on `(`, the first column name is at offset 1, so a `Word` at offset 2 means a
		// type follows (col-def list).
		typed := isIdentKind(p.peekKindAt(2))
		p.advance() // (
		if typed {
			defs, err := p.parseFieldDefList()
			if err != nil {
				return tableRef{}, err
			}
			columnDefs = defs
		} else {
			for {
				column, err := p.expectIdentifier()
				if err != nil {
					return tableRef{}, err
				}
				columnAliases = append(columnAliases, column)
				if p.peek().Kind != tokComma {
					break
				}
				p.advance()
			}
			if err := p.expect(tokRParen); err != nil {
				return tableRef{}, err
			}
		}
	}
	// An SRF is implicitly lateral; Lateral records only whether the keyword was written.
	return tableRef{
		Name: name, DB: dbQualifier, Alias: alias, IsFunc: isFunc, Args: args, ArgNames: argNames, Star: star, ColumnAliases: columnAliases, ColumnDefs: columnDefs, Lateral: lateral,
		NamePos: tokPos(namePos), AliasPos: aliasPos, ListOpen: listOpen, ListClose: listClose, Src: src,
		Depth: nestDepth(p.depth),
	}, nil
}

// parseJsonTable parses `JSON_TABLE(ctx, path [AS n] COLUMNS (col, …)) [AS alias]` (json-table.md §3,
// T1). The caller has verified the `JSON_TABLE` keyword + `(`. An explicit PLAN clause and a PASSING
// clause are the deferred T2 (0A000).
func (p *parser) parseJsonTable() (tableRef, error) {
	p.advance() // JSON_TABLE
	p.advance() // (
	ctx, err := p.parseExpr()
	if err != nil {
		return tableRef{}, err
	}
	p.skipFormatJSON()
	if err := p.expect(tokComma); err != nil {
		return tableRef{}, err
	}
	path, err := p.parseExpr()
	if err != nil {
		return tableRef{}, err
	}
	// An optional `AS name` for the root path (the path-name) is accepted and ignored (it only matters
	// with an explicit PLAN clause, the deferred T2).
	if p.peekKeyword() == "as" {
		p.advance()
		if _, err := p.expectIdentifier(); err != nil {
			return tableRef{}, err
		}
	}
	passing, err := p.parseJSONPassing()
	if err != nil {
		return tableRef{}, err
	}
	if err := p.expectKeyword("columns"); err != nil {
		return tableRef{}, err
	}
	columns, err := p.parseJtColumns()
	if err != nil {
		return tableRef{}, err
	}
	// An explicit PLAN clause is the deferred T2 slice.
	if p.peekKeyword() == "plan" {
		return tableRef{}, newError(FeatureNotSupported, "JSON_TABLE explicit PLAN clause is not supported yet")
	}
	if err := p.expect(tokRParen); err != nil {
		return tableRef{}, err
	}
	var alias *string
	if p.peekKeyword() == "as" {
		p.advance()
		a, err := p.expectIdentifier()
		if err != nil {
			return tableRef{}, err
		}
		alias = &a
	} else if t := p.peek(); t.Kind == tokQuotedIdent || (t.Kind == tokWord && !isTableRefStopKeyword(t.Word)) {
		a := t.Word
		p.advance()
		alias = &a
	}
	name := "json_table"
	if alias != nil {
		name = *alias
	}
	return tableRef{
		Name:      name,
		Alias:     alias,
		JsonTable: &jsonTable{Ctx: &ctx, Path: &path, Passing: passing, Columns: columns},
	}, nil
}

// parseJtColumns parses a parenthesized `JSON_TABLE` `COLUMNS` list — `"(" jt_column ("," jt_column)*
// ")"`.
func (p *parser) parseJtColumns() ([]jtColumn, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	first, err := p.parseJtColumn()
	if err != nil {
		return nil, err
	}
	cols := []jtColumn{first}
	for p.peek().Kind == tokComma {
		p.advance()
		c, err := p.parseJtColumn()
		if err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	return cols, nil
}

// parseJtColumn parses one `JSON_TABLE` column: `NESTED [PATH] p [AS n] COLUMNS (…)`, `name FOR
// ORDINALITY`, `name type EXISTS [PATH p] [ON ERROR]`, or a regular `name type [PATH p] [wrapper]
// [quotes] [ON …]` column (json-table.md §3.3).
func (p *parser) parseJtColumn() (jtColumn, error) {
	if p.peekKeyword() == "nested" {
		p.advance() // NESTED
		if p.peekKeyword() == "path" {
			p.advance()
		}
		tok := p.advance()
		if tok.Kind != tokStr {
			return nil, newError(SyntaxError, "expected a string path after NESTED PATH")
		}
		path := tok.Word
		if p.peekKeyword() == "as" {
			p.advance()
			if _, err := p.expectIdentifier(); err != nil {
				return nil, err
			}
		}
		if err := p.expectKeyword("columns"); err != nil {
			return nil, err
		}
		// Each NESTED level is one more nesting level of the statement (cost.md §7, json.md §6.4):
		// a deep NESTED chain recurses in the parser and the planner.
		if err := p.deepen(); err != nil {
			return nil, err
		}
		columns, err := p.parseJtColumns()
		if err != nil {
			return nil, err
		}
		p.undeepen()
		return &jtColumnNested{Path: path, Columns: columns}, nil
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	// `name FOR ORDINALITY`.
	if p.peekKeyword() == "for" {
		p.advance()
		if err := p.expectKeyword("ordinality"); err != nil {
			return nil, err
		}
		return &jtColumnOrdinality{Name: name}, nil
	}
	// `name type …` — preserve any array suffix for both column kinds.
	typeName, err := p.expectTypeName()
	if err != nil {
		return nil, err
	}
	typeName = bpcharName(typeName)
	array, err := p.consumeArrayBrackets()
	if err != nil {
		return nil, err
	}
	// `EXISTS` column.
	if p.peekKeyword() == "exists" {
		p.advance()
		path, err := p.parseJtPathClause()
		if err != nil {
			return nil, err
		}
		onError, err := p.parseJSONOnErrorOnly()
		if err != nil {
			return nil, err
		}
		return &jtColumnExists{Name: name, TypeName: typeName, Array: array, Path: path, OnError: onError}, nil
	}
	// A regular column.
	p.skipFormatJSON()
	path, err := p.parseJtPathClause()
	if err != nil {
		return nil, err
	}
	wrapper, keepQuotes, err := p.parseJSONWrapperQuotes()
	if err != nil {
		return nil, err
	}
	onEmpty, onError, err := p.parseJSONOnClauses()
	if err != nil {
		return nil, err
	}
	return &jtColumnRegular{
		Name:       name,
		TypeName:   typeName,
		Array:      array,
		Path:       path,
		Wrapper:    wrapper,
		KeepQuotes: keepQuotes,
		OnEmpty:    onEmpty,
		OnError:    onError,
	}, nil
}

// parseJtPathClause parses an optional `PATH '<string>'` clause on a JSON_TABLE column → the literal
// path string, or nil when absent (the column then defaults to `$.<name>`).
func (p *parser) parseJtPathClause() (*string, error) {
	if p.peekKeyword() != "path" {
		return nil, nil
	}
	p.advance()
	tok := p.advance()
	if tok.Kind != tokStr {
		return nil, newError(SyntaxError, "expected a string after PATH")
	}
	s := tok.Word
	return &s, nil
}

// parseDerivedTable parses a DERIVED TABLE — `"(" query_expr ")" derived_alias?` (grammar.md §42) —
// or a PARENTHESIZED JOIN `"(" table_ref join_clause+ ")" derived_alias?` (§15). The caller has
// verified the next token is `(`. A derived table is recognized when SELECT, WITH, or VALUES follows
// the `(` (the §26 leading-SELECT lookahead, a §8 cross-core surface); any other leading `(` is a
// parenthesized join, which may not follow LATERAL (42601). The alias is OPTIONAL (PostgreSQL 18
// relaxed the old mandatory-alias rule): present, it is the label and may carry a column-rename list;
// absent, the relation has no qualifier (its bare columns still resolve). An aliased join is the
// derived table `(SELECT * FROM <join>) AS alias`; an unaliased one keeps its inner labels visible
// (JoinGroup). Name/Alias carry the alias (empty when none).
func (p *parser) parseDerivedTable(lateral bool) (tableRef, error) {
	// Consume the opening `(`. The body is a query_expr (a leading SELECT/WITH), a VALUES list
	// (a leading VALUES) — FROM (VALUES (e…),(e…)), a computed relation of literal rows
	// (spec/design/grammar.md §42) — or a parenthesized join.
	p.advance()
	var body *queryExpr
	var values [][]*exprNode
	joinGroup := false
	// A set operator after a VALUES list makes the body a query with a VALUES operand (grammar.md
	// §25): rewind and parse it as one.
	start, depth, furthest := p.pos, p.depth, p.furthest
	var valuesRows [][]*exprNode
	if p.peekKeyword() == "values" {
		v, err := p.parseValuesBody()
		if err != nil {
			return tableRef{}, err
		}
		switch p.peekKeyword() {
		case "union", "intersect", "except":
			p.pos, p.depth, p.furthest = start, depth, furthest
		default:
			valuesRows = v
		}
	}
	switch {
	case valuesRows != nil:
		v := valuesRows
		// A trailing ORDER BY / LIMIT / OFFSET makes the body the query
		// `SELECT * FROM (VALUES …) ORDER BY … LIMIT …` (valuesQuery).
		var trailing selectStmt
		if err := p.parseOrderBy(&trailing); err != nil {
			return tableRef{}, err
		}
		if err := p.parseLimitOffset(&trailing); err != nil {
			return tableRef{}, err
		}
		if len(trailing.OrderBy) == 0 && trailing.Limit == nil && trailing.Offset == nil {
			values = v
		} else {
			b := valuesQuery(v, &trailing)
			body = &b
		}
	case p.atSubqueryStart():
		// A leading SELECT, or a nested WITH (cte.md §7), is a query_expr body.
		b, err := p.parseSubquery()
		if err != nil {
			return tableRef{}, err
		}
		body = &b
	case lateral:
		return tableRef{}, newError(SyntaxError, "LATERAL must be followed by a subquery or a function call")
	default:
		b, err := p.parseJoinGroup()
		if err != nil {
			return tableRef{}, err
		}
		body = &b
		joinGroup = true
	}
	if err := p.expect(tokRParen); err != nil {
		return tableRef{}, err
	}
	// The alias is optional, parsed exactly like a base table's.
	var alias *string
	if p.peekKeyword() == "as" {
		p.advance()
		a, err := p.expectIdentifier()
		if err != nil {
			return tableRef{}, err
		}
		alias = &a
	} else if t := p.peek(); t.Kind == tokQuotedIdent || (t.Kind == tokWord && !isTableRefStopKeyword(t.Word)) {
		a := t.Word
		p.advance()
		alias = &a
	}
	// Optional column-rename list `(c1, c2, …)` — only when a table alias was given (PG: a column
	// list with no preceding alias name is a syntax error; the bare `(` falls through and a later
	// token check rejects it).
	var columnAliases []string
	if alias != nil && p.peek().Kind == tokLParen {
		p.advance()
		for {
			c, err := p.expectIdentifier()
			if err != nil {
				return tableRef{}, err
			}
			columnAliases = append(columnAliases, c)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return tableRef{}, err
		}
	}
	name := ""
	if alias != nil {
		name = *alias
	}
	// An unaliased join keeps its inner relation labels visible to the enclosing query.
	if joinGroup && alias == nil {
		body.Select.JoinGroup = true
	}
	return tableRef{Name: name, Alias: alias, Subquery: body, Values: values, ColumnAliases: columnAliases}, nil
}

// parseValuesBody parses a VALUES-body's rows — VALUES "(" expr ("," expr)* ")" ("," …)*
// (spec/design/grammar.md §42), the body of a FROM (VALUES …) derived table. The caller has
// verified the next keyword is VALUES (here consumed). Each row is a parenthesized list of GENERAL
// expressions (unlike the INSERT … VALUES slot, which is a literal/$N/DEFAULT); arity equality
// across rows and per-column type unification are resolve-time concerns (the executor's planValues).
// At least one row, each with at least one value. A trailing ORDER BY / LIMIT / OFFSET is the
// caller's (parseDerivedTable).
func (p *parser) parseValuesBody() ([][]*exprNode, error) {
	if err := p.expectKeyword("values"); err != nil {
		return nil, err
	}
	var rows [][]*exprNode
	for {
		if err := p.expect(tokLParen); err != nil {
			return nil, err
		}
		var row []*exprNode
		for {
			e, err := p.parseValuesValue()
			if err != nil {
				return nil, err
			}
			row = append(row, &e)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		rows = append(rows, row)
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	return rows, nil
}

// parseValuesValue parses one value of a VALUES-body row: a general expression. A value that is
// exactly the bare word DEFAULT is the keyword, as in an INSERT slot, and is allowed only in the
// plain INSERT … VALUES source: here it is 42601 (PostgreSQL: "DEFAULT is not allowed in this
// context").
func (p *parser) parseValuesValue() (exprNode, error) {
	if p.peekKeyword() == "default" && (p.peekKindAt(1) == tokComma || p.peekKindAt(1) == tokRParen) {
		return exprNode{}, newError(SyntaxError, "DEFAULT is not allowed in this context")
	}
	return p.parseExpr()
}

// parseJoinClause parses one join_clause if a join keyword begins here (returns ok=false to end
// the FROM chain). CROSS JOIN has no ON; the INNER/outer kinds require ON <expr> (a missing ON
// is 42601). The outer kinds (LEFT/RIGHT/FULL [OUTER]) parse into the AST but are rejected at
// execution (0A000) — spec/design/grammar.md §15.
func (p *parser) parseJoinClause() (joinClause, bool, error) {
	// An optional leading NATURAL (grammar.md §15) makes the join derive its USING list from the
	// common column names. It is non-reserved (in the table-ref stop set so it is not swallowed as
	// the prior relation's alias); once consumed it MUST be followed by a join (a NATURAL CROSS JOIN
	// / bare NATURAL <non-join> is 42601), and takes no ON/USING.
	natural := p.peekKeyword() == "natural"
	if natural {
		p.advance()
	}
	kw := p.peekKeyword()
	var kind joinKind
	isCross := false
	switch kw {
	case "join": // a bare JOIN is INNER
		p.advance()
		kind = joinInner
	case "inner":
		p.advance()
		if err := p.expectKeyword("join"); err != nil {
			return joinClause{}, false, err
		}
		kind = joinInner
	case "cross":
		if natural {
			return joinClause{}, false, newError(SyntaxError, "NATURAL CROSS JOIN is not allowed")
		}
		p.advance()
		if err := p.expectKeyword("join"); err != nil {
			return joinClause{}, false, err
		}
		kind = joinCross
		isCross = true
	case "left", "right", "full":
		p.advance()
		if p.peekKeyword() == "outer" { // optional OUTER
			p.advance()
		}
		if err := p.expectKeyword("join"); err != nil {
			return joinClause{}, false, err
		}
		switch kw {
		case "left":
			kind = joinLeft
		case "right":
			kind = joinRight
		default:
			kind = joinFull
		}
	default:
		// After NATURAL a join keyword is required; otherwise the FROM chain just ends here.
		if natural {
			return joinClause{}, false, newError(SyntaxError, "NATURAL must be followed by a join")
		}
		return joinClause{}, false, nil
	}
	table, err := p.parseTableRef()
	if err != nil {
		return joinClause{}, false, err
	}
	// A non-CROSS, non-NATURAL join takes either `ON <expr>` or `USING (col, …)` (grammar.md §15).
	// A NATURAL join derives its condition (no ON/USING), and CROSS takes none. USING is not
	// reserved (§3): it is the join condition only as the keyword immediately following the right
	// table_ref. The column list has one or more names; an empty list is a 42601.
	var on *exprNode
	var using []string
	switch {
	case isCross || natural:
		// no condition (NATURAL derives it; CROSS has none)
	case p.peekKeyword() == "using":
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return joinClause{}, false, err
		}
		name, err := p.expectIdentifier()
		if err != nil {
			return joinClause{}, false, err
		}
		using = []string{name}
		for p.peek().Kind == tokComma {
			p.advance()
			name, err := p.expectIdentifier()
			if err != nil {
				return joinClause{}, false, err
			}
			using = append(using, name)
		}
		if err := p.expect(tokRParen); err != nil {
			return joinClause{}, false, err
		}
	default:
		if err := p.expectKeyword("on"); err != nil {
			return joinClause{}, false, err
		}
		e, err := p.parseExpr()
		if err != nil {
			return joinClause{}, false, err
		}
		on = &e
	}
	return joinClause{Kind: kind, Table: table, On: on, Using: using, Natural: natural}, true, nil
}

// isBareLabelStopKeyword reports whether kw (a bare word, already folded) may NOT be a select
// item's bare output label — after a complete expression it needs `AS`. Exactly PostgreSQL's
// AS_LABEL keywords (kwlist.h): words that begin a clause after a select item, continue a type
// name, or introduce an interval field or a window/aggregate postfix. Any other bare word after an
// expression is the item's output label. This set is a CLAUDE.md §8 cross-core determinism
// surface (spec/design/grammar.md §8).
func isBareLabelStopKeyword(kw string) bool {
	switch kw {
	case "array", "as", "char", "character", "create", "day", "except", "fetch", "filter",
		"for", "from", "grant", "group", "having", "hour", "intersect", "into", "isnull",
		"limit", "minute", "month", "notnull", "offset", "on", "order", "over", "overlaps",
		"precision", "returning", "second", "to", "union", "varying", "where", "window",
		"with", "within", "without", "year":
		return true
	}
	return false
}

// isTableRefStopKeyword reports whether kw (a bare word, already folded) is a keyword that may legally
// follow a table_ref, and so must NOT be swallowed as an implicit table alias: a trailing
// clause keyword (where/order/limit/offset) or any join-machinery keyword
// (join/inner/cross/left/right/full/outer/on). `as` is handled separately. This set is a
// CLAUDE.md §8 cross-core determinism surface (spec/design/grammar.md §15).
func isTableRefStopKeyword(kw string) bool {
	switch kw {
	case "where", "group", "having", "order", "limit", "offset",
		"join", "inner", "cross", "left", "right", "full", "outer", "on", "as",
		// USING introduces a join condition after the right table_ref (`JOIN b USING (k)`), so it
		// must not be swallowed as `b`'s implicit alias (grammar.md §15).
		"using",
		// NATURAL prefixes a join (`a NATURAL JOIN b`), so it must not be swallowed as the prior
		// relation's alias (grammar.md §15).
		"natural",
		// set operators end a SELECT core — they must not be swallowed as an implicit table
		// alias (`FROM a UNION ...` is a UNION, not a table `a` aliased `union`). §25.
		"union", "intersect", "except",
		// RETURNING ends an INSERT ... SELECT source — it must not be swallowed as the
		// source's implicit table alias (`... SELECT v FROM t RETURNING v` is the INSERT's
		// clause). §32; PostgreSQL fully reserves the word.
		"returning",
		// WINDOW ends a SELECT core's FROM — it introduces the named-window clause and must
		// not be swallowed as an implicit table alias (`FROM t WINDOW w AS …`). window.md §5.
		"window",
		// FETCH FIRST … ends a query as LIMIT does (`FROM t FETCH FIRST ROW ONLY`). grammar.md §9.
		"fetch":
		return true
	default:
		return false
	}
}

// parseOrderBy parses an optional `ORDER BY <key> ("," <key>)*`, where each key is a bare
// column with an optional ASC/DESC and an optional NULLS FIRST|LAST, setting the keys on
// sel. NullsFirst is resolved here: explicit if given, else the direction default (ASC ->
// last, DESC -> first). A bare NULLS not followed by FIRST/LAST is a syntax error (42601).
// Leaves sel.OrderBy nil when there is no ORDER BY (spec/grammar/grammar.ebnf `order_by`).
// parseGroupBy parses `group_by ::= "GROUP" "BY" group_item ("," group_item)*` (grammar.md §18),
// after WHERE and before ORDER BY. Each term is an ordinary column, a parenthesized column group, or
// ROLLUP/CUBE/GROUPING SETS (spec/design/aggregates.md §12); every grouping column is a
// bare/qualified column (the same narrowing ORDER BY makes). `GROUP` is not reserved, so it is a
// clause only when immediately followed by `BY`.
func (p *parser) parseGroupBy(sel *selectStmt) error {
	if p.peekKeyword() != "group" {
		return nil
	}
	p.advance() // GROUP
	if err := p.expectKeyword("by"); err != nil {
		return err
	}
	for {
		item, err := p.parseGroupItem()
		if err != nil {
			return err
		}
		sel.GroupBy = append(sel.GroupBy, item)
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	return nil
}

// parseGroupItem parses one GROUP BY grouping term — a ROLLUP/CUBE/GROUPING SETS construct, or an
// ordinary column group (a bare column, a parenthesized `(a, b)`, or the empty set `()`). Also used
// for the elements of a GROUPING SETS list (which may nest these forms). ROLLUP/CUBE/GROUPING/SETS
// are unreserved, recognized by lookahead only.
func (p *parser) parseGroupItem() (groupItem, error) {
	switch p.peekKeyword() {
	case "rollup":
		p.advance()
		groups, err := p.parseGroupSetList()
		return groupItem{Kind: groupRollup, Groups: groups}, err
	case "cube":
		p.advance()
		groups, err := p.parseGroupSetList()
		return groupItem{Kind: groupCube, Groups: groups}, err
	case "grouping":
		if p.peekKeywordAt(1) == "sets" {
			p.advance() // GROUPING
			p.advance() // SETS
			if err := p.expect(tokLParen); err != nil {
				return groupItem{}, err
			}
			var elems []groupItem
			for {
				elem, err := p.parseGroupItem()
				if err != nil {
					return groupItem{}, err
				}
				elems = append(elems, elem)
				if p.peek().Kind == tokComma {
					p.advance()
					continue
				}
				break
			}
			if err := p.expect(tokRParen); err != nil {
				return groupItem{}, err
			}
			return groupItem{Kind: groupGroupingSets, Elems: elems}, nil
		}
	}
	cols, err := p.parseGroupSet()
	return groupItem{Kind: groupSet, Cols: cols}, err
}

// parseGroupSetList parses the parenthesized `( group_set ("," group_set)* )` argument list of
// ROLLUP / CUBE, where each element is a grouping expression group (spec/design/aggregates.md §12/§15).
func (p *parser) parseGroupSetList() ([][]exprNode, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	var sets [][]exprNode
	for {
		set, err := p.parseGroupSet()
		if err != nil {
			return nil, err
		}
		sets = append(sets, set)
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	return sets, nil
}

// parseGroupSet parses a single grouping "expression group": the empty set `()`, or one general
// expression — a bare/qualified column, a select-list ordinal (a bare integer literal), an output
// alias, or any expression (aggregates.md §15). A bare row constructor `(a, b)`, however
// parenthesized, is a column group, flattened into its members (PostgreSQL's implicit-row
// rule); a parenthesized expression is ordinary expression syntax, so `(a + v) % 4` and
// `(a) + 1` are single terms.
func (p *parser) parseGroupSet() ([]exprNode, error) {
	if p.peek().Kind == tokLParen && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokRParen {
		p.advance()
		p.advance()
		return []exprNode{}, nil
	}
	start := p.pos
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	// The term is a bare row exactly when the most recent bare row began inside it and only `(`
	// precede that row's own `(` — an explicit `ROW(…)` puts its keyword there.
	bare := p.bareRowStart >= start
	for i := start; bare && i < p.bareRowStart; i++ {
		bare = p.tokens[i].Kind == tokLParen
	}
	if e.Kind == exprRow && bare {
		return e.RowItems, nil
	}
	return []exprNode{e}, nil
}

// columnRefExpr builds a bare or qualified column-reference Expr from a parsed column_ref (the GROUP
// BY grouping terms are columns only — spec/design/aggregates.md §12).
func columnRefExpr(qualifier, col string) exprNode {
	if qualifier != "" {
		return exprNode{Kind: exprQualifiedColumn, Qualifier: qualifier, Column: col}
	}
	return exprNode{Kind: exprColumn, Column: col}
}

// parseHaving parses `having_clause ::= "HAVING" expr` (grammar.md §19), after GROUP BY and
// before ORDER BY. `HAVING` is not reserved; the predicate is a general expression (it may
// reference aggregates) checked for boolean at resolve.
func (p *parser) parseHaving(sel *selectStmt) error {
	if p.peekKeyword() != "having" {
		return nil
	}
	p.advance() // HAVING
	h, err := p.parseExpr()
	if err != nil {
		return err
	}
	sel.Having = &h
	return nil
}

// parseOrderBy parses the query / set-operation `ORDER BY`. Each key is parsed as a general
// expression and classified into one of the three OrderKey modes (grammar.md §10): a bare integer
// literal (the unary-minus fold makes `-1` one negative Int) is an ordinal; a bare (optionally
// COLLATE-wrapped) column reference is a column key (kept on the fast path so PK-scan elision + the
// column's collation still apply); anything else is a general expression key. (WITHIN GROUP inlines
// its own column-only loop, so an integer there is a 42601 — matching PostgreSQL where a WITHIN GROUP
// integer is a constant, not an ordinal.)
func (p *parser) parseOrderBy(sel *selectStmt) error {
	if p.peekKeyword() != "order" {
		return nil
	}
	p.advance()
	if err := p.expectKeyword("by"); err != nil {
		return err
	}
	for {
		expr, err := p.parseExpr()
		if err != nil {
			return err
		}
		collation, descending, nullsFirst, err := p.parseSortSuffix()
		if err != nil {
			return err
		}
		sel.OrderBy = append(sel.OrderBy, classifyOrderKey(expr, collation, descending, nullsFirst, true))
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	return nil
}

// parseAggOrderBy parses an in-aggregate `ORDER BY key [, …]` (aggregates.md §22), the cursor on
// ORDER. Keys are general expressions classified with allowOrdinal OFF, so a bare integer is a
// constant key (PostgreSQL), as in WITHIN GROUP.
func (p *parser) parseAggOrderBy() ([]orderKey, error) {
	p.advance()
	if err := p.expectKeyword("by"); err != nil {
		return nil, err
	}
	keys := []orderKey{}
	for {
		expr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		collation, descending, nullsFirst, err := p.parseSortSuffix()
		if err != nil {
			return nil, err
		}
		keys = append(keys, classifyOrderKey(expr, collation, descending, nullsFirst, false))
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	return keys, nil
}

// classifyOrderKey classifies a parsed ORDER BY key expression into one of the three OrderKey modes
// (grammar.md §10). allowOrdinal matches PostgreSQL's rule that only a bare integer constant is an
// ordinal — and only in a query/set-operation ORDER BY: when set, an integer literal (positive, or
// negative via the parser's unary-minus-on-literal fold) is an ordinal; when clear (WITHIN GROUP), the
// same bare integer falls through to a constant expression key. A bare column reference — directly, or
// wrapped in a COLLATE that parseExpr absorbed (`ORDER BY name COLLATE "x"`) — is a column key carrying
// that collation, so it stays on the fast path (PK-scan elision, per-column collation); every other
// shape is a general expression key.
func classifyOrderKey(expr exprNode, collation string, descending, nullsFirst, allowOrdinal bool) orderKey {
	switch expr.Kind {
	case exprLiteral:
		if allowOrdinal && expr.Literal != nil && expr.Literal.Kind == literalInt {
			ord := expr.Literal.Int
			return orderKey{Ordinal: &ord, Pos: expr.Pos, Collation: collation, Descending: descending, NullsFirst: nullsFirst}
		}
	case exprColumn:
		return orderKey{Column: expr.Column, Pos: expr.Pos, Collation: collation, Descending: descending, NullsFirst: nullsFirst}
	case exprQualifiedColumn:
		return orderKey{Qualifier: expr.Qualifier, Column: expr.Column, Pos: expr.Pos, Collation: collation, Descending: descending, NullsFirst: nullsFirst}
	case exprCollate:
		// parseExpr folds a trailing `COLLATE "x"` into the key (collation.md §1). When it wraps a bare
		// column, unwrap back to a column key carrying that explicit collation — exactly the column-only
		// OrderKey the old parser built, so the column fast path is byte-identical.
		if inner := expr.Collate.Inner; inner.Kind == exprColumn {
			return orderKey{Column: inner.Column, Pos: inner.Pos, Collation: expr.Collate.Collation, CollatePos: expr.Collate.CollatePos, Descending: descending, NullsFirst: nullsFirst}
		} else if inner.Kind == exprQualifiedColumn {
			return orderKey{Qualifier: inner.Qualifier, Column: inner.Column, Pos: inner.Pos, Collation: expr.Collate.Collation, CollatePos: expr.Collate.CollatePos, Descending: descending, NullsFirst: nullsFirst}
		}
	}
	return orderKey{Expr: &expr, Collation: collation, Descending: descending, NullsFirst: nullsFirst}
}

// parseSortSuffix parses the trailing modifiers shared by every sort key: an optional `COLLATE
// "name"`, an optional `ASC`/`DESC` direction, and an optional `NULLS FIRST|LAST`. It returns
// (collation, descending, nullsFirst); nullsFirst is resolved here — explicit if given, else the
// direction default (ASC → NULLS LAST, DESC → NULLS FIRST: NULL is the largest value, the PostgreSQL
// model, grammar.md §10). A bare `NULLS` not followed by FIRST/LAST is 42601. Used by both the query
// ORDER BY (after a column ref) and the window ORDER BY (after a general expression).
func (p *parser) parseSortSuffix() (string, bool, bool, error) {
	collation := ""
	if p.peekKeyword() == "collate" {
		p.advance()
		c, err := p.expectCollationName()
		if err != nil {
			return "", false, false, err
		}
		collation = c
	}
	descending := false
	switch p.peekKeyword() {
	case "asc":
		p.advance()
	case "desc":
		p.advance()
		descending = true
	}
	nullsFirst := descending
	if p.peekKeyword() == "nulls" {
		p.advance()
		switch p.peekKeyword() {
		case "first":
			p.advance()
			nullsFirst = true
		case "last":
			p.advance()
			nullsFirst = false
		default:
			return "", false, false, newError(SyntaxError, "NULLS must be followed by FIRST or LAST")
		}
	}
	return collation, descending, nullsFirst, nil
}

// parseLimitOffset parses an optional trailing `LIMIT <count>` (or its FETCH spelling) and/or
// `OFFSET <count>` in either order, each at most once (a repeat is a syntax error, 42601), setting
// the resolved non-negative counts on sel (spec/grammar/grammar.ebnf `limit_offset`). A count of ALL
// or NULL leaves the count unset: no limit, no offset (grammar.md §9).
func (p *parser) parseLimitOffset(sel *selectStmt) error {
	limited, offsetSeen := false, false
	for {
		switch p.peekKeyword() {
		case "limit":
			if limited {
				return newError(SyntaxError, "duplicate LIMIT clause")
			}
			limited = true
			p.advance()
			if p.peekKeyword() == "all" {
				p.advance()
				continue
			}
			n, err := p.parseOptionalCount(true)
			if err != nil {
				return err
			}
			sel.Limit = n
		case "fetch":
			if limited {
				return newError(SyntaxError, "duplicate LIMIT clause")
			}
			limited = true
			n, err := p.parseFetchFirst()
			if err != nil {
				return err
			}
			sel.Limit = n
		case "offset":
			if offsetSeen {
				return newError(SyntaxError, "duplicate OFFSET clause")
			}
			offsetSeen = true
			p.advance()
			n, err := p.parseOptionalCount(false)
			if err != nil {
				return err
			}
			sel.Offset = n
			if k := p.peekKeyword(); k == "row" || k == "rows" {
				p.advance()
			}
		default:
			return nil
		}
	}
}

// parseFetchFirst parses `FETCH {FIRST | NEXT} [count | NULL] {ROW | ROWS} ONLY`, the standard
// spelling of LIMIT (grammar.md §9), the cursor on FETCH. The count defaults to 1. WITH TIES is 0A000.
func (p *parser) parseFetchFirst() (*rowCount, error) {
	p.advance() // FETCH
	if k := p.peekKeyword(); k != "first" && k != "next" {
		return nil, newError(SyntaxError, "FETCH must be followed by FIRST or NEXT")
	}
	p.advance()
	n := &rowCount{Value: 1}
	if k := p.peekKeyword(); k != "row" && k != "rows" {
		var err error
		if n, err = p.parseOptionalCount(true); err != nil {
			return nil, err
		}
		if k := p.peekKeyword(); k != "row" && k != "rows" {
			return nil, newError(SyntaxError, "expected ROW or ROWS")
		}
	}
	p.advance()
	if p.peekKeyword() == "with" {
		p.advance()
		if err := p.expectKeyword("ties"); err != nil {
			return nil, err
		}
		return nil, newError(FeatureNotSupported, "WITH TIES is not supported")
	}
	if err := p.expectKeyword("only"); err != nil {
		return nil, err
	}
	return n, nil
}

// parseOptionalCount is parseCount admitting NULL, which is no count (nil).
func (p *parser) parseOptionalCount(isLimit bool) (*rowCount, error) {
	if p.peekKeyword() == "null" {
		p.advance()
		return nil, nil
	}
	n, err := p.parseCount(isLimit)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// parseCount parses a LIMIT/OFFSET count: a non-negative integer literal or a bind parameter
// $n. A literal's sign is folded as in parseLiteral; a negative value is rejected with 2201W
// (LIMIT) / 2201X (OFFSET), and a magnitude over i64's max traps 22003 (the value -0 folds to 0
// and is accepted). isLimit selects which structured error to raise. A parameter's value is
// checked when the statement is planned.
func (p *parser) parseCount(isLimit bool) (rowCount, error) {
	if p.peek().Kind == tokParam {
		return rowCount{Param: int(p.advance().Int)}, nil
	}
	v, err := p.parseCountLiteral(isLimit)
	return rowCount{Value: v}, err
}

func (p *parser) parseCountLiteral(isLimit bool) (int64, error) {
	negate := false
	if p.peek().Kind == tokMinus {
		p.advance()
		negate = true
	}
	t := p.advance()
	if t.Kind != tokInt {
		return 0, newError(SyntaxError, "expected an integer count")
	}
	v, ok := foldInt(t.Int, negate)
	if !ok {
		return 0, newError(NumericValueOutOfRange,
			"value out of range: count exceeds the maximum signed 64-bit value")
	}
	if v < 0 {
		if isLimit {
			return 0, newError(InvalidRowCountInLimitClause, "LIMIT must not be negative")
		}
		return 0, newError(InvalidRowCountInOffsetClause, "OFFSET must not be negative")
	}
	return v, nil
}

// parseAssignments parses the comma-separated `column = {expr | DEFAULT}` list after SET — UPDATE, a
// MERGE's UPDATE action, and ON CONFLICT DO UPDATE. A dotted target (`SET x.f = …`) names field f of
// column x (PostgreSQL); resolution refuses it (42703 for an unknown x).
func (p *parser) parseAssignments() ([]assignment, error) {
	var assignments []assignment
	for {
		pos := p.here()
		column, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		field := ""
		for p.peek().Kind == tokDot {
			p.advance()
			name, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			if field == "" {
				field = name
			}
		}
		if err := p.expect(tokEq); err != nil {
			return nil, err
		}
		isDefault, value, err := p.parseAssignmentRHS()
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, assignment{Column: column, Pos: pos, Field: field, IsDefault: isDefault, Value: value})
		if p.peek().Kind != tokComma {
			return assignments, nil
		}
		p.advance()
	}
}

// parseAssignmentRHS parses the RHS of one `SET col = …` assignment — shared by standalone UPDATE
// and ON CONFLICT DO UPDATE. It reports isDefault for the DEFAULT form, which is special only when
// it is the complete RHS: keywords are legal identifiers, so `SET x = default + 1` keeps parsing
// `default` as a column reference (grammar.md §16). The placeholder value is never resolved.
func (p *parser) parseAssignmentRHS() (bool, exprNode, error) {
	nextKeyword := p.peekKeywordAt(1)
	nextKind := p.peekKindAt(1)
	if p.peekKeyword() == "default" && (nextKind == tokComma || nextKind == tokRParen ||
		nextKind == tokEof || nextKeyword == "from" || nextKeyword == "where" || nextKeyword == "returning" || nextKeyword == "when") {
		p.advance()
		return true, exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}}, nil
	}
	value, err := p.parseExpr()
	return false, value, err
}

// parseTargetAlias parses the optional alias of a write target, its `AS` optional: a bare alias is
// any word a FROM item's could be (isTableRefStopKeyword) but one of the stop words, which begin the
// statement's next clause.
func (p *parser) parseTargetAlias(stop ...string) (*string, error) {
	if p.peekKeyword() == "as" {
		p.advance()
		a, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		return &a, nil
	}
	if t := p.peek(); t.Kind == tokQuotedIdent || (t.Kind == tokWord && !isTableRefStopKeyword(t.Word) && !slices.Contains(stop, t.Word)) {
		p.advance()
		a := t.Word
		return &a, nil
	}
	return nil, nil
}

// parseUpdate parses `UPDATE <table> [[AS] alias] SET <col> = <operand> [, <col> = <operand>]*
// [FROM <from_list>] [WHERE <pred>] [RETURNING …]`. With a FROM list the result is the mergeStmt the
// statement means (grammar.md §64), else the update.
func (p *parser) parseUpdate() (*update, *mergeStmt, error) {
	if err := p.expectKeyword("update"); err != nil {
		return nil, nil, err
	}
	tablePos := p.here()
	dbQualifier, table, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, nil, err
	}
	alias, err := p.parseTargetAlias("set")
	if err != nil {
		return nil, nil, err
	}
	if err := p.expectKeyword("set"); err != nil {
		return nil, nil, err
	}

	assignments, err := p.parseAssignments()
	if err != nil {
		return nil, nil, err
	}
	if p.peekKeyword() == "from" {
		joined, err := p.parseJoinedWrite(mergeOriginUpdate, mergeClause{Action: mergeUpdate, Assignments: assignments})
		if err != nil {
			return nil, nil, err
		}
		joined.Table, joined.TablePos, joined.DB, joined.Alias = table, tablePos, dbQualifier, alias
		return nil, joined, nil
	}
	filter, err := p.parseOptionalWhere()
	if err != nil {
		return nil, nil, err
	}
	returning, err := p.parseReturning()
	if err != nil {
		return nil, nil, err
	}
	return &update{Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Assignments: assignments, Filter: filter, Returning: returning}, nil, nil
}

// parseJoinedWrite parses the rest of a joined UPDATE / DELETE, the cursor on FROM / USING
// (grammar.md §64): the from list, the WHERE as the join condition (TRUE without one), and RETURNING.
// clause is the statement's one WHEN MATCHED clause. The caller fills in the target.
func (p *parser) parseJoinedWrite(origin mergeOrigin, clause mergeClause) (*mergeStmt, error) {
	p.advance() // FROM / USING
	from, joins, err := p.parseFromClause()
	if err != nil {
		return nil, err
	}
	source, sourceLabel := joinedSource(from, joins)
	on := exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalBool, Bool: true}}
	filter, err := p.parseOptionalWhere()
	if err != nil {
		return nil, err
	}
	if filter != nil {
		on = *filter
	}
	returning, err := p.parseReturning()
	if err != nil {
		return nil, err
	}
	clause.Kind = mergeMatched
	return &mergeStmt{
		Origin: origin, Source: source, SourceLabel: sourceLabel, On: on,
		Clauses: []mergeClause{clause}, Returning: returning,
	}, nil
}

// joinedSource is the source query of a MERGE or a joined write over its FROM items (merge.md §3), and
// the source's own label. A single item is `SELECT * FROM item`; several are one unaliased join group,
// whose inner labels stay visible and which has no label of its own (merge.md §2).
func joinedSource(from tableRef, joins []joinClause) (queryExpr, *string) {
	if len(joins) > 0 {
		source := joinGroupBody(from, joins)
		source.Select.JoinGroup = true
		return source, nil
	}
	var label *string
	if from.Alias != nil {
		l := *from.Alias
		label = &l
	} else if from.Subquery == nil && from.Values == nil && from.Name != "" {
		l := from.Name
		label = &l
	}
	return queryExpr{Select: &selectStmt{Items: selectItems{All: true}, From: &from}}, label
}

// parseMerge parses `MERGE INTO target [[AS] alias] USING source_ref ON cond when_clause+
// [RETURNING …]` (spec/design/merge.md §1). The source is one table_ref, carried as `SELECT * FROM
// source_ref`; a parenthesized join, or a join after the source, is 0A000 (§12). A clause after an
// unconditional clause of the same kind is 42601 here, before any name resolves (PostgreSQL's
// order).
func (p *parser) parseMerge() (*mergeStmt, error) {
	if err := p.expectKeyword("merge"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("into"); err != nil {
		return nil, err
	}
	tablePos := p.here()
	dbQualifier, table, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, err
	}
	alias, err := p.parseTargetAlias()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("using"); err != nil {
		return nil, err
	}
	// The source is one FROM item: a table_ref, possibly followed by joins (`USING a JOIN b ON p ON
	// cond`). A joined source — written so, or as an unaliased parenthesized join — is the unaliased
	// join group `SELECT * FROM a JOIN b …`, whose inner labels stay visible (merge.md §2); an aliased
	// parenthesized join is an ordinary derived table.
	first, err := p.parseTableRef()
	if err != nil {
		return nil, err
	}
	from, joins := spliceLeadingGroup(first, nil)
	for {
		j, ok, err := p.parseJoinClause()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		joins = append(joins, j)
	}
	source, sourceLabel := joinedSource(from, joins)
	if err := p.expectKeyword("on"); err != nil {
		return nil, err
	}
	on, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	var clauses []mergeClause
	for p.peekKeyword() == "when" {
		c, err := p.parseMergeClause()
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, c)
	}
	if len(clauses) == 0 {
		return nil, newError(SyntaxError, "MERGE requires at least one WHEN clause")
	}
	for _, kind := range []mergeMatch{mergeMatched, mergeNotMatchedByTarget, mergeNotMatchedBySource} {
		unconditional := false
		for _, c := range clauses {
			if c.Kind != kind {
				continue
			}
			if unconditional {
				return nil, newError(SyntaxError, "unreachable WHEN clause specified after unconditional WHEN clause")
			}
			unconditional = c.Condition == nil
		}
	}
	returning, err := p.parseReturning()
	if err != nil {
		return nil, err
	}
	return &mergeStmt{
		Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Source: source,
		SourceLabel: sourceLabel, On: on, Clauses: clauses, Returning: returning,
	}, nil
}

// parseMergeClause parses one `WHEN [NOT] MATCHED [BY SOURCE | BY TARGET] [AND cond] THEN action`
// (merge.md §1). An action the clause kind does not allow (INSERT for MATCHED / BY SOURCE, UPDATE or
// DELETE for NOT MATCHED) is 42601, as in PostgreSQL's grammar.
func (p *parser) parseMergeClause() (mergeClause, error) {
	var c mergeClause
	if err := p.expectKeyword("when"); err != nil {
		return c, err
	}
	if p.peekKeyword() == "not" {
		p.advance()
		if err := p.expectKeyword("matched"); err != nil {
			return c, err
		}
		c.Kind = mergeNotMatchedByTarget
		if p.peekKeyword() == "by" {
			p.advance()
			switch p.peekKeyword() {
			case "source":
				p.advance()
				c.Kind = mergeNotMatchedBySource
			case "target":
				p.advance()
			default:
				return c, newError(SyntaxError, "expected SOURCE or TARGET after NOT MATCHED BY")
			}
		}
	} else {
		if err := p.expectKeyword("matched"); err != nil {
			return c, err
		}
		c.Kind = mergeMatched
	}
	if p.peekKeyword() == "and" {
		p.advance()
		cond, err := p.parseExpr()
		if err != nil {
			return c, err
		}
		c.Condition = &cond
	}
	if err := p.expectKeyword("then"); err != nil {
		return c, err
	}
	kw := p.peekKeyword()
	switch {
	case kw == "do":
		p.advance()
		if err := p.expectKeyword("nothing"); err != nil {
			return c, err
		}
		c.Action = mergeDoNothing
	case kw == "update" && c.Kind != mergeNotMatchedByTarget:
		p.advance()
		if err := p.expectKeyword("set"); err != nil {
			return c, err
		}
		assignments, err := p.parseAssignments()
		if err != nil {
			return c, err
		}
		c.Assignments = assignments
		c.Action = mergeUpdate
	case kw == "delete" && c.Kind != mergeNotMatchedByTarget:
		p.advance()
		c.Action = mergeDelete
	case kw == "insert" && c.Kind == mergeNotMatchedByTarget:
		p.advance()
		if err := p.parseMergeInsert(&c); err != nil {
			return c, err
		}
		c.Action = mergeInsert
	default:
		return c, newError(SyntaxError, "unexpected MERGE action "+strings.ToUpper(kw))
	}
	return c, nil
}

// parseMergeInsert parses a MERGE `INSERT` action after its keyword (merge.md §1): an optional column
// list, an optional `OVERRIDING { SYSTEM | USER } VALUE`, then `VALUES ( slot, … )` or `DEFAULT
// VALUES` (which takes neither, as for INSERT).
func (p *parser) parseMergeInsert(c *mergeClause) error {
	if p.peek().Kind == tokLParen {
		p.advance()
		c.Columns = []string{}
		for {
			c.ColumnPos = append(c.ColumnPos, p.here())
			name, err := p.expectIdentifier()
			if err != nil {
				return err
			}
			c.Columns = append(c.Columns, name)
			t := p.advance()
			if t.Kind == tokComma {
				continue
			}
			if t.Kind == tokRParen {
				break
			}
			return newError(SyntaxError, "expected ',' or ')'")
		}
	}
	if p.peekKeyword() == "overriding" {
		p.advance()
		var mode overridingKind
		switch p.peekKeyword() {
		case "system":
			mode = overridingSystem
		case "user":
			mode = overridingUser
		default:
			return newError(SyntaxError, "expected SYSTEM or USER after OVERRIDING")
		}
		p.advance()
		if err := p.expectKeyword("value"); err != nil {
			return err
		}
		c.Overriding = &mode
	}
	if p.peekKeyword() == "default" {
		if c.Columns != nil || c.Overriding != nil {
			return newError(SyntaxError, "DEFAULT VALUES cannot be combined with a column list or OVERRIDING")
		}
		p.advance()
		if err := p.expectKeyword("values"); err != nil {
			return err
		}
		c.Columns = []string{}
		return nil
	}
	if err := p.expectKeyword("values"); err != nil {
		return err
	}
	if err := p.expect(tokLParen); err != nil {
		return err
	}
	for {
		next := p.peekKindAt(1)
		if p.peekKeyword() == "default" && (next == tokComma || next == tokRParen) {
			p.advance()
			c.Values = append(c.Values, mergeValue{IsDefault: true})
		} else {
			e, err := p.parseExpr()
			if err != nil {
				return err
			}
			c.Values = append(c.Values, mergeValue{Expr: e})
		}
		t := p.advance()
		if t.Kind == tokComma {
			continue
		}
		if t.Kind == tokRParen {
			break
		}
		return newError(SyntaxError, "expected ',' or ')'")
	}
	return nil
}

// parseDelete parses `DELETE FROM <table> [[AS] alias] [USING <from_list>] [WHERE <pred>]
// [RETURNING …]`. No WHERE deletes all rows. With a USING list the result is the mergeStmt the
// statement means (grammar.md §64), else the delete.
func (p *parser) parseDelete() (*deleteStmt, *mergeStmt, error) {
	if err := p.expectKeyword("delete"); err != nil {
		return nil, nil, err
	}
	if err := p.expectKeyword("from"); err != nil {
		return nil, nil, err
	}
	tablePos := p.here()
	dbQualifier, table, err := p.parseQualifiedTableName()
	if err != nil {
		return nil, nil, err
	}
	alias, err := p.parseTargetAlias()
	if err != nil {
		return nil, nil, err
	}
	if p.peekKeyword() == "using" {
		joined, err := p.parseJoinedWrite(mergeOriginDelete, mergeClause{Action: mergeDelete})
		if err != nil {
			return nil, nil, err
		}
		joined.Table, joined.TablePos, joined.DB, joined.Alias = table, tablePos, dbQualifier, alias
		return nil, joined, nil
	}
	filter, err := p.parseOptionalWhere()
	if err != nil {
		return nil, nil, err
	}
	returning, err := p.parseReturning()
	if err != nil {
		return nil, nil, err
	}
	return &deleteStmt{Table: table, TablePos: tablePos, DB: dbQualifier, Alias: alias, Filter: filter, Returning: returning}, nil, nil
}

// parseOptionalWhere parses an optional trailing `WHERE <expr>` (shared by
// SELECT / UPDATE / DELETE). The expression must resolve to boolean (checked by the
// executor).
func (p *parser) parseOptionalWhere() (*exprNode, error) {
	if p.peekKeyword() != "where" {
		return nil, nil
	}
	p.advance()
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// parseReturning parses an optional terminal `RETURNING <select_items>` clause (shared by
// INSERT/UPDATE/DELETE — spec/design/grammar.md §32). RETURNING is not reserved (§3): it is a
// clause only in this trailing position (and it joins the table_ref implicit-alias stop set,
// so an `INSERT ... SELECT` source never swallows it — §15). An optional
// `WITH (OLD AS o, NEW AS n)` prefix aliases either row-version pseudo-relation; AS is mandatory
// and each version may occur once. The item list is the ordinary select-items production (`*` or
// expressions with optional AS labels); an empty list fails in parseExpr (42601).
func (p *parser) parseReturning() (*returningClause, error) {
	if p.peekKeyword() != "returning" {
		return nil, nil
	}
	p.advance() // RETURNING
	var oldAlias, newAlias *string
	if p.peekKeyword() == "with" && p.peekKindAt(1) == tokLParen &&
		(p.peekKeywordAt(2) == "old" || p.peekKeywordAt(2) == "new") && p.peekKeywordAt(3) == "as" {
		p.advance() // WITH
		if err := p.expect(tokLParen); err != nil {
			return nil, err
		}
		for {
			version := p.peekKeyword()
			if version != "old" && version != "new" {
				return nil, newError(SyntaxError, "expected OLD or NEW in RETURNING WITH")
			}
			p.advance()
			if err := p.expectKeyword("as"); err != nil {
				return nil, err
			}
			alias, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			slot := &oldAlias
			if version == "new" {
				slot = &newAlias
			}
			if *slot != nil {
				return nil, newError(SyntaxError, strings.ToUpper(version)+" cannot be specified multiple times")
			}
			*slot = &alias
			if p.peek().Kind == tokComma {
				p.advance()
				continue
			}
			if err := p.expect(tokRParen); err != nil {
				return nil, err
			}
			break
		}
	}
	items, err := p.parseSelectItems()
	if err != nil {
		return nil, err
	}
	return &returningClause{OldAlias: oldAlias, NewAlias: newAlias, Items: items}, nil
}

func (p *parser) parseSelectItems() (selectItems, error) {
	if p.peek().Kind == tokStar && p.peekKindAt(1) != tokComma {
		starPos := tokPos(p.pos)
		starSrcPos := p.here()
		p.advance()
		return selectItems{All: true, StarPos: starPos, StarSrcPos: starSrcPos}, nil
	}
	var items []selectItem
	for {
		// A bare `*` beside other items (grammar.md §8), at any position. No alias.
		if p.peek().Kind == tokStar {
			items = append(items, selectItem{Expr: exprNode{Kind: exprStar, Pos: p.here(), StarPos: tokPos(p.pos)}})
			p.advance()
			if p.peek().Kind == tokComma {
				p.advance()
				continue
			}
			break
		}
		// `t.*` — a qualified star (all columns of the relation labeled `t`), a select-list /
		// RETURNING item MIXABLE with other items (grammar.md §15). Recognized by the three-token
		// shape `identifier "." "*"` before the general expr parser, so `t.col` (Dot then a word)
		// and `a * b` (no Dot) are untouched, and a bare `*` was already handled above. No alias.
		if isIdentKind(p.peek().Kind) && p.peekKindAt(1) == tokDot && p.peekKindAt(2) == tokStar {
			starPos := tokPos(p.pos)
			qualifierPos := p.here()
			qualifier, err := p.expectIdentifier()
			if err != nil {
				return selectItems{}, err
			}
			p.advance() // .
			p.advance() // *
			items = append(items, selectItem{Expr: exprNode{Kind: exprQualifiedStar, Pos: qualifierPos, Qualifier: qualifier, StarPos: starPos}})
			if p.peek().Kind == tokComma {
				p.advance()
				continue
			}
			break
		}
		e, err := p.parseExpr()
		if err != nil {
			return selectItems{}, err
		}
		// Optional output label, `AS alias` or a bare label (spec/grammar/grammar.ebnf
		// `select_item`). `AS` is not reserved, so it is taken as an alias marker only here,
		// after a complete expr. Without `AS`, a quoted identifier, or a bare word outside the
		// no-bare-label set, is the label (grammar.md §8). The alias never enters resolution.
		var alias *string
		t := p.peek()
		if t.Kind == tokWord && t.Word == "as" {
			p.advance()
			name, err := p.expectIdentifier()
			if err != nil {
				return selectItems{}, err
			}
			alias = &name
		} else if t.Kind == tokQuotedIdent || (t.Kind == tokWord && !isBareLabelStopKeyword(t.Word)) {
			name, err := p.expectIdentifier()
			if err != nil {
				return selectItems{}, err
			}
			alias = &name
		}
		items = append(items, selectItem{Expr: e, Alias: alias})
		if p.peek().Kind == tokComma {
			p.advance()
			continue
		}
		break
	}
	return selectItems{Items: items}, nil
}

// --- expression precedence ladder (spec/grammar/grammar.ebnf `expr`) ----------
// Loosest to tightest: OR < AND < NOT < comparison/IS NULL < additive <
// multiplicative < unary minus < primary. One function per level keeps the grammar
// legible (CLAUDE.md §10). The precedence is authored data (spec/functions/catalog.toml);
// this ladder must agree with it.

// parseExpr is the entry point for WHERE, the SELECT list, and UPDATE assignment values.
func (p *parser) parseExpr() (exprNode, error) {
	// A fresh sub-expression is one nesting level deeper (parens, ARRAY/ROW/CASE/function
	// operands, subscript indices all re-enter here). Bounds the recursive descent itself.
	if err := p.deepen(); err != nil {
		return exprNode{}, err
	}
	e, err := p.parseOr()
	if err != nil {
		return exprNode{}, err
	}
	p.undeepen()
	return e, nil
}

func (p *parser) parseOr() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseAnd()
	if err != nil {
		return exprNode{}, err
	}
	for p.peekKeyword() == "or" {
		if err := p.deepen(); err != nil { // each chained OR is one more AST level
			return exprNode{}, err
		}
		pos := p.here()
		p.advance()
		rhs, err := p.parseAnd()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(opOr, lhs, rhs, pos)
	}
	p.depth = base
	return lhs, nil
}

func (p *parser) parseAnd() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseNot()
	if err != nil {
		return exprNode{}, err
	}
	for p.peekKeyword() == "and" {
		if err := p.deepen(); err != nil { // each chained AND is one more AST level
			return exprNode{}, err
		}
		pos := p.here()
		p.advance()
		rhs, err := p.parseNot()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(opAnd, lhs, rhs, pos)
	}
	p.depth = base
	return lhs, nil
}

func (p *parser) parseNot() (exprNode, error) {
	// A qualified column has structural priority over keyword-led expressions (§3): `not.v`
	// starts with the relation label `not`, not the unary operator. The primary parser applies
	// the same rule before literals / CAST / CASE / current-date spellings.
	if p.peekKeyword() == "not" && !p.atQualifiedColumnRef() {
		notPos := p.here()
		p.advance()
		// right-associative: NOT NOT x — each NOT is one more AST level (recursion here, so the
		// depth guard also protects the parser's own stack).
		if err := p.deepen(); err != nil {
			return exprNode{}, err
		}
		operand, err := p.parseNot()
		if err != nil {
			return exprNode{}, err
		}
		p.undeepen()
		return exprNode{Kind: exprUnary, Unary: &unaryExpr{Op: opNot, Operand: operand}, Pos: notPos}, nil
	}
	return p.parseComparison()
}

// parseComparison parses one comparison, a postfix IS [NOT] NULL, or
// IS [NOT] DISTINCT FROM, all non-associative: `a = b = c` is a syntax error, and
// `a + 1 IS NULL` binds as `(a + 1) IS NULL`. After the shared `IS` `NOT`? it dispatches
// on the NULL vs DISTINCT FROM keyword (spec/grammar/grammar.ebnf `comparison`).
// A boolean test may follow any of them but IS DISTINCT FROM, and another boolean test:
// `a > 1 IS TRUE` tests the comparison (grammar.md §66).
func (p *parser) parseComparison() (exprNode, error) {
	// start is the token index where the left operand begins (an IN list's expansion bound).
	start := p.pos
	lhs, err := p.parseConcat()
	if err != nil {
		return exprNode{}, err
	}
	e, err := p.parseComparisonTail(lhs, start)
	if err != nil || e.Kind == exprIsDistinct {
		return e, err
	}
	base := p.depth
	for p.atBoolTest() {
		if err := p.deepen(); err != nil { // each chained test is one more AST level
			return exprNode{}, err
		}
		if e, err = p.parseComparisonTail(e, start); err != nil {
			return exprNode{}, err
		}
	}
	p.depth = base
	return e, nil
}

// atBoolTest reports whether `IS [NOT] {TRUE | FALSE | UNKNOWN}` follows.
func (p *parser) atBoolTest() bool {
	if p.peekKeyword() != "is" {
		return false
	}
	at := 1
	if p.peekKeywordAt(1) == "not" {
		at = 2
	}
	switch p.peekKeywordAt(at) {
	case "true", "false", "unknown":
		return true
	}
	return false
}

// parseComparisonTail parses the comparison that follows lhs, or returns lhs when none does. start is
// the token index where lhs began.
func (p *parser) parseComparisonTail(lhs exprNode, start int) (exprNode, error) {
	if p.peekKeyword() == "is" {
		isPos := p.here()
		p.advance()
		negated := false
		if p.peekKeyword() == "not" {
			p.advance()
			negated = true
		}
		// IS [NOT] DISTINCT FROM <concat> — NULL-safe equality; else IS [NOT] NULL.
		if p.peekKeyword() == "distinct" {
			p.advance()
			if err := p.expectKeyword("from"); err != nil {
				return exprNode{}, err
			}
			rhs, err := p.parseConcat()
			if err != nil {
				return exprNode{}, err
			}
			return exprNode{Kind: exprIsDistinct, IsDistinct: &isDistinctExpr{Lhs: lhs, Rhs: rhs, Negated: negated}, Pos: isPos}, nil
		}
		// IS [NOT] {TRUE | FALSE | UNKNOWN} — the boolean tests (grammar.md §66).
		test, isTest := boolTestTrue, true
		switch p.peekKeyword() {
		case "true":
		case "false":
			test = boolTestFalse
		case "unknown":
			test = boolTestUnknown
		default:
			isTest = false
		}
		if isTest {
			p.advanceSyntaxWord()
			return exprNode{Kind: exprIsBool, IsBoolOf: &isBoolExpr{Operand: lhs, Test: test, Negated: negated}}, nil
		}
		// IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [(WITH|WITHOUT) UNIQUE [KEYS]] — the SQL/JSON
		// well-formedness predicate (json-sql-functions.md §5).
		if p.peekKeyword() == "json" {
			p.advance()
			kind := jPKValue
			switch p.peekKeyword() {
			case "value":
				p.advance()
				kind = jPKValue
			case "scalar":
				p.advance()
				kind = jPKScalar
			case "array":
				p.advance()
				kind = jPKArray
			case "object":
				p.advance()
				kind = jPKObject
			}
			// The unique-keys clause: `(WITH|WITHOUT) UNIQUE [KEYS]`. Consume `WITH`/`WITHOUT` only
			// when `UNIQUE` follows (a two-token lookahead — `WITH` otherwise starts no
			// expression-level clause here). `KEYS` is optional.
			uniqueKeys := false
			if w := p.peekKeyword(); (w == "with" || w == "without") && p.peekKeywordAt(1) == "unique" {
				p.advance() // WITH / WITHOUT
				p.advance() // UNIQUE
				if p.peekKeyword() == "keys" {
					p.advance()
				}
				uniqueKeys = w == "with"
			}
			return exprNode{Kind: exprIsJson, IsJsonOf: &isJsonExpr{Operand: lhs, Negated: negated, Kind: kind, UniqueKeys: uniqueKeys}}, nil
		}
		if err := p.expectKeyword("null"); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprIsNull, IsNullOf: &isNullExpr{Operand: lhs, Negated: negated}}, nil
	}
	// `NOT`? (`IN` (...) | `BETWEEN` lo `AND` hi) — a `NOT` here is consumed only when followed
	// by one of these postfix-predicate keywords (two-token lookahead; the prefix `NOT` was
	// already taken by parseNot). Non-associative, at the comparison level (grammar.md §20-§21).
	predNegated := p.peekKeyword() == "not" &&
		(p.peekKeywordAt(1) == "in" || p.peekKeywordAt(1) == "between" ||
			p.peekKeywordAt(1) == "like" || p.peekKeywordAt(1) == "ilike" ||
			p.peekKeywordAt(1) == "similar" && p.peekKeywordAt(2) == "to")
	// The operator's position: the `NOT` of a negated form, else the keyword (PostgreSQL's).
	opPos := p.here()
	if predNegated {
		p.advance() // NOT
	}
	if p.peekKeyword() == "in" {
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		// `IN (SELECT ...)` is the uncorrelated IN-subquery (grammar.md §26), disambiguated by a
		// leading `SELECT` (or a nested `WITH` — cte.md §7); otherwise a non-empty value list
		// (`IN ()` is a 42601 syntax error).
		if p.atSubqueryStart() {
			q, err := p.parseSubquery()
			if err != nil {
				return exprNode{}, err
			}
			if err := p.expect(tokRParen); err != nil {
				return exprNode{}, err
			}
			return exprNode{Kind: exprInSubquery, InSubquery: &inSubqueryExpr{Lhs: lhs, Query: q, Negated: predNegated}, Pos: opPos}, nil
		}
		// The list is parsed flat and resolves to one flat node (grammar.md §20), but each element
		// holds its own copy of the left operand, so the operand's token count times the element
		// count is bounded (spec/design/cost.md §7f): 54001, no position.
		consumed := start + 2
		if predNegated {
			consumed++
		}
		lhsTokens := max(p.pos-consumed, 1)
		// A non-empty value list (`IN ()` — parseConcat on `)` is a 42601 syntax error).
		first, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		list := []exprNode{first}
		for p.peek().Kind == tokComma {
			p.advance()
			elem, err := p.parseConcat()
			if err != nil {
				return exprNode{}, err
			}
			list = append(list, elem)
			if lhsTokens*len(list) > maxInListExpansion {
				return exprNode{}, newError(StatementTooComplex, fmt.Sprintf(
					"statement too complex: IN list expansion exceeds the maximum of %d", maxInListExpansion,
				))
			}
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprIn, In: &inExpr{Lhs: lhs, List: list, Negated: predNegated}, Pos: opPos}, nil
	}
	if p.peekKeyword() == "between" {
		p.advance()
		// Both bounds parse at the CONCAT level (one tighter than comparison), which never
		// consumes `AND` (a looser level owned by parseAnd). So the BETWEEN's structural `AND` is
		// matched here and `x BETWEEN a AND b AND c` parses as `(x BETWEEN a AND b) AND c`
		// (grammar.md §21); a `||` bound still works.
		lo, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expectKeyword("and"); err != nil {
			return exprNode{}, err
		}
		hi, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprBetween, Between: &betweenExpr{Lhs: lhs, Lo: lo, Hi: hi, Negated: predNegated}, Pos: opPos}, nil
	}
	// LIKE / ILIKE (exact name) — grammar.md §22. `ilike` is just another peeked keyword.
	// An `ESCAPE e` clause desugars, as in PostgreSQL, to the pattern `like_escape(p, e)`; a bare NULL
	// or `$N` pattern/escape is typed text by the function's signature (grammar.md §22).
	if p.peekKeyword() == "like" || p.peekKeyword() == "ilike" {
		insensitive := p.peekKeyword() == "ilike"
		likePos := p.here()
		p.advance()
		rhs, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		if p.peekKeyword() == "escape" {
			p.advance()
			escape, err := p.parseConcat()
			if err != nil {
				return exprNode{}, err
			}
			pattern := rhs
			rhs = exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{
				Name: "like_escape",
				Args: []*exprNode{&pattern, &escape},
			}, Pos: likePos}
		}
		return exprNode{Kind: exprLike, Like: &likeExpr{Lhs: lhs, Rhs: rhs, Negated: predNegated, Insensitive: insensitive}, Pos: opPos}, nil
	}
	// `[NOT] SIMILAR TO p [ESCAPE e]` (grammar.md §22c) desugars, as in PostgreSQL, to
	// `s ~ similar_to_escape(p [, e])` (`!~` for NOT) on a regex node flagged Similar, which compiles
	// the pattern dot-all (regex.md §8f).
	if p.peekKeyword() == "similar" && p.peekKeywordAt(1) == "to" {
		similarPos := p.here()
		p.advance() // SIMILAR
		p.advance() // TO
		pattern, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		args := []*exprNode{&pattern}
		if p.peekKeyword() == "escape" {
			p.advance()
			escape, err := p.parseConcat()
			if err != nil {
				return exprNode{}, err
			}
			args = append(args, &escape)
		}
		rhs := exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: "similar_to_escape", Args: args}, Pos: similarPos}
		return exprNode{Kind: exprRegex, Regex: &regexExpr{Lhs: lhs, Rhs: rhs, Negated: predNegated, Similar: true}, Pos: opPos}, nil
	}
	// `~` / `~*` / `!~` / `!~*` — regex match (grammar.md §22b, regex.md). Punctuation operators, so
	// `negated`/`insensitive` come from the token itself; there is no `NOT ~` keyword form (`NOT x ~ p`
	// is the prefix-NOT over the whole match, taken a level up). The pattern is one CONCAT expression.
	var rxNegated, rxInsensitive bool
	rxMatch := true
	switch p.peek().Kind {
	case tokTilde:
	case tokTildeStar:
		rxInsensitive = true
	case tokBangTilde:
		rxNegated = true
	case tokBangTildeStar:
		rxNegated, rxInsensitive = true, true
	default:
		rxMatch = false
	}
	if rxMatch {
		p.advance()
		rhs, err := p.parseConcat()
		if err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprRegex, Regex: &regexExpr{Lhs: lhs, Rhs: rhs, Negated: rxNegated, Insensitive: rxInsensitive}, Pos: opPos}, nil
	}
	var op binaryOp
	switch p.peek().Kind {
	case tokEq:
		op = opEq
	case tokNe:
		op = opNe
	case tokLt:
		op = opLt
	case tokGt:
		op = opGt
	case tokLe:
		op = opLe
	case tokGe:
		op = opGe
	default:
		return lhs, nil
	}
	p.advance()
	// `op ANY/SOME/ALL ( array )` — a quantified array comparison (grammar.md §41): a quantifier
	// may stand in for the ordinary right operand. SOME folds to ANY.
	if kw := p.peekKeyword(); kw == "all" || kw == "any" || kw == "some" {
		all := kw == "all"
		p.advance() // ANY / SOME / ALL
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		// A leading `SELECT` is the SUBQUERY form `op ANY/ALL(SELECT …)` — the subquery spelling of
		// IN (array-functions.md §11.6), the §26 leading-`SELECT` lookahead (or a nested `WITH` —
		// cte.md §7); anything else is the array operand (§11.1).
		if p.atSubqueryStart() {
			query, err := p.parseSubquery()
			if err != nil {
				return exprNode{}, err
			}
			if err := p.expect(tokRParen); err != nil {
				return exprNode{}, err
			}
			return exprNode{Kind: exprQuantifiedSubquery, QuantifiedSubquery: &quantifiedSubqueryExpr{Op: op, All: all, Lhs: lhs, Query: query}, Pos: opPos}, nil
		}
		array, err := p.parseExpr() // a full expression resolving to an array
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprQuantified, Quantified: &quantifiedExpr{Op: op, All: all, Lhs: lhs, Array: array}, Pos: opPos}, nil
	}
	rhs, err := p.parseConcat()
	if err != nil {
		return exprNode{}, err
	}
	return newBinaryExpr(op, lhs, rhs, opPos), nil
}

// parseConcat parses the "any other operator" level (grammar.md §39/§40, array-functions.md §8/§10):
// one rung tighter than the comparisons, looser than additive, left-associative. It hosts `||` array
// concatenation plus the `@>`/`<@`/`&&` array containment/overlap operators — all the same precedence
// in PostgreSQL. Each operand is an additive expression, so `a + b || c` is `(a + b) || c`; chaining
// mixes freely (`a || b @> c` is `(a || b) @> c`).
func (p *parser) parseConcat() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseAdditive()
	if err != nil {
		return exprNode{}, err
	}
	for {
		var op binaryOp
		switch p.peek().Kind {
		case tokConcat:
			op = opConcat
		case tokContains:
			op = opContains
		case tokJsonPathExists:
			op = opJsonPathExists
		case tokJsonPathMatch:
			op = opJsonPathMatch
		case tokContainedBy:
			op = opContainedBy
		case tokOverlaps:
			op = opOverlaps
		case tokStrictlyLeft:
			op = opStrictlyLeft
		case tokStrictlyRight:
			op = opStrictlyRight
		case tokNotExtendRight:
			op = opNotExtendRight
		case tokNotExtendLeft:
			op = opNotExtendLeft
		case tokAdjacent:
			op = opAdjacent
		// The jsonb accessor operators (json-sql-functions.md §1) — "any other operator" precedence,
		// same level as `@>`/`||`, left-associative (`doc -> 'a' -> 'b'`).
		case tokArrow:
			op = opJsonGet
		case tokArrowText:
			op = opJsonGetText
		case tokHashArrow:
			op = opJsonGetPath
		case tokHashArrowText:
			op = opJsonGetPathText
		case tokQuestion:
			op = opJsonHasKey
		case tokQuestionPipe:
			op = opJsonHasAnyKey
		case tokQuestionAmp:
			op = opJsonHasAllKeys
		case tokHashMinus:
			op = opJsonDeletePath
		// A generic operator (grammar.md §4): left-associative at this rung, as PostgreSQL's Op. A
		// lone `^` has its own rung (parseExponent).
		case tokOp:
			if isCaret(p.peek()) {
				p.depth = base
				return lhs, nil
			}
			switch p.peek().Word {
			case "&":
				op = opBitAnd
			case "|":
				op = opBitOr
			case "#":
				op = opBitXor
			default:
				op = opGeneric
			}
		default:
			p.depth = base
			return lhs, nil
		}
		if err := p.deepen(); err != nil { // each chained operator is one more AST level
			return exprNode{}, err
		}
		pos := p.here()
		sym := p.advance().Word
		rhs, err := p.parseAdditive()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(op, lhs, rhs, pos)
		if op == opGeneric {
			lhs.Binary.Sym = sym
		}
	}
}

func (p *parser) parseAdditive() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseMultiplicative()
	if err != nil {
		return exprNode{}, err
	}
	for {
		var op binaryOp
		switch p.peek().Kind {
		case tokPlus:
			op = opAdd
		case tokMinus:
			op = opSub
		default:
			p.depth = base
			return lhs, nil
		}
		if err := p.deepen(); err != nil { // each chained +/- is one more AST level (`1+1+…`)
			return exprNode{}, err
		}
		pos := p.here()
		p.advance()
		rhs, err := p.parseMultiplicative()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(op, lhs, rhs, pos)
	}
}

func (p *parser) parseMultiplicative() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseExponent()
	if err != nil {
		return exprNode{}, err
	}
	for {
		var op binaryOp
		switch p.peek().Kind {
		case tokStar:
			op = opMul
		case tokSlash:
			op = opDiv
		case tokPercent:
			op = opMod
		default:
			p.depth = base
			return lhs, nil
		}
		if err := p.deepen(); err != nil { // each chained * / % is one more AST level
			return exprNode{}, err
		}
		pos := p.here()
		p.advance()
		rhs, err := p.parseExponent()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(op, lhs, rhs, pos)
	}
}

// parseExponent parses the `^` rung (grammar.md §4): PostgreSQL's %left '^', tighter than `* / %`
// and looser than AT TIME ZONE, unary minus and `::`. jed has no built-in `^`; the symbol lexes as a
// generic-operator token and resolves, like one, against the host operators registered for it
// (42883 with none).
func (p *parser) parseExponent() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseAtTimeZone()
	if err != nil {
		return exprNode{}, err
	}
	for isCaret(p.peek()) {
		if err := p.deepen(); err != nil { // each chained ^ is one more AST level
			return exprNode{}, err
		}
		pos := p.here()
		p.advance()
		rhs, err := p.parseAtTimeZone()
		if err != nil {
			return exprNode{}, err
		}
		lhs = newBinaryExpr(opGeneric, lhs, rhs, pos)
		lhs.Binary.Sym = "^"
	}
	p.depth = base
	return lhs, nil
}

// isCaret reports whether a token is the lone `^` — lexed as a generic-operator token but ranked on
// its own rung (grammar.md §4), as PostgreSQL's '^'.
func isCaret(t token) bool {
	return t.Kind == tokOp && t.Word == "^"
}

// parseAtTimeZone parses the `AT TIME ZONE` rung (grammar.md §49, timezones.md §6): a
// left-associative infix operator binding tighter than `* / %`, additive, and the comparisons, looser
// than COLLATE / `::` / unary minus (PostgreSQL's %left AT). `value AT TIME ZONE zone` desugars to the
// function call `timezone(zone, value)` — PostgreSQL's own implementation — so the resolver/evaluator/
// cost have one path for the operator and the bare call. AT/TIME/ZONE are non-reserved (matched as a
// three-token sequence), so a bare column named at/time/zone is unaffected.
func (p *parser) parseAtTimeZone() (exprNode, error) {
	base := p.depth
	lhs, err := p.parseUnary()
	if err != nil {
		return exprNode{}, err
	}
	for p.peekKeyword() == "at" && p.peekKeywordAt(1) == "time" && p.peekKeywordAt(2) == "zone" {
		if err := p.deepen(); err != nil { // each chained AT TIME ZONE is one more AST level
			return exprNode{}, err
		}
		at := p.here()
		p.advance() // AT
		p.advance() // TIME
		p.advance() // ZONE
		zone, err := p.parseUnary()
		if err != nil {
			return exprNode{}, err
		}
		prev := lhs // capture before reassigning, so the &-of-value stays stable
		lhs = exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{
			Name: "timezone",
			Args: []*exprNode{&zone, &prev},
		}, Pos: at}
	}
	p.depth = base
	return lhs, nil
}

func (p *parser) parseUnary() (exprNode, error) {
	if p.peek().Kind == tokMinus {
		minus := p.here()
		p.advance()
		// Fold unary-minus-of-an-integer-literal into one negative literal, so i64's
		// minimum is representable and the literal range-checks against context. SUPPRESSED
		// when a `::` immediately follows: `::` binds tighter than unary minus (PostgreSQL),
		// so `-N::T` is `-(N::T)` — the cast applies to the unsigned magnitude first
		// (grammar.md §37). A one-token lookahead on the token AFTER the literal.
		if p.peek().Kind == tokInt && p.peekKindAt(1) != tokDoubleColon {
			lit := intLiteral(p.advance().Int, true)
			return exprNode{Kind: exprLiteral, Literal: &lit, Pos: minus}, nil
		}
		// Fold unary-minus of a decimal literal into one negative decimal literal (decimal
		// negation never overflows). Same `::` suppression.
		if p.peek().Kind == tokDecimal && p.peekKindAt(1) != tokDoubleColon {
			t := p.advance()
			return exprNode{Kind: exprLiteral, Literal: &literal{
				Kind: literalDecimal, Dec: decimalFromDigitsScale(true, t.Word, uint32(t.Int)),
			}, Pos: minus}, nil
		}
		// each chained unary `-` is one more AST level (recursion here, so the depth guard also
		// protects the parser's own stack against `- - - … x`).
		if err := p.deepen(); err != nil {
			return exprNode{}, err
		}
		operand, err := p.parseUnary()
		if err != nil {
			return exprNode{}, err
		}
		p.undeepen()
		// A minus over a folded numeric literal folds again, as PostgreSQL's doNegate does through
		// any depth of minus and parentheses (`- -5`, `-(-2147483648)` — types.md §6).
		if operand.Kind == exprLiteral {
			if lit, ok := negateLiteral(operand.Literal); ok {
				return exprNode{Kind: exprLiteral, Literal: &lit, Pos: minus}, nil
			}
		}
		return exprNode{Kind: exprUnary, Unary: &unaryExpr{Op: opNeg, Operand: operand}, Pos: minus}, nil
	}
	if _, ok := prefixOperatorSymbol(p.peek()); ok {
		return p.parsePrefixOperator()
	}
	return p.parsePostfix()
}

// parsePrefixOperator parses a prefix operator (grammar.md §4, PostgreSQL's `qual_Op a_expr`): any
// operator token that is not one of the arithmetic or comparison symbols, applied to everything to
// its right that binds tighter than the "any other operator" rung — an additive expression, so
// `@ 1 + 2` is `@ (1 + 2)` and `@ 1 || 2` is `(@ 1) || 2`.
func (p *parser) parsePrefixOperator() (exprNode, error) {
	pos := p.here()
	sym, _ := prefixOperatorSymbol(p.advance())
	// each chained prefix operator is one more AST level, as unary `-`.
	if err := p.deepen(); err != nil {
		return exprNode{}, err
	}
	operand, err := p.parseAdditive()
	if err != nil {
		return exprNode{}, err
	}
	p.undeepen()
	return exprNode{Kind: exprUnary, Unary: &unaryExpr{Op: opGenericPrefix, Sym: sym, Operand: operand}, Pos: pos}, nil
}

// prefixOperatorSymbol is the spelling of an operator token usable as a prefix operator
// (grammar.md §4): PostgreSQL's Op tokens — a generic operator, or a symbol jed ranks at the "any
// other operator" or pattern rung — and not the arithmetic, comparison or `=>` tokens, nor `^`
// (PostgreSQL's own '^' token, which has no prefix form). Unary `-` is parsed by its own rule.
func prefixOperatorSymbol(t token) (string, bool) {
	switch t.Kind {
	case tokOp:
		if isCaret(t) {
			return "", false
		}
		return t.Word, true
	case tokConcat, tokContains, tokJsonPathExists, tokJsonPathMatch, tokContainedBy, tokOverlaps,
		tokStrictlyLeft, tokStrictlyRight, tokNotExtendRight, tokNotExtendLeft, tokAdjacent,
		tokArrow, tokArrowText, tokHashArrow, tokHashArrowText, tokQuestion, tokQuestionPipe,
		tokQuestionAmp, tokHashMinus, tokTilde, tokTildeStar, tokBangTilde, tokBangTildeStar:
		return renderToken(t), true
	}
	return "", false
}

// parsePostfix parses a primary optionally followed by one or more postfix operators, applied
// left-to-right in token order: a `::type` PostgreSQL typecast (grammar.md §37) or a `.field` /
// `.*` composite field selection (spec/design/composite.md §S4). `expr :: type` desugars to
// CAST(expr AS type) here at parse time — one resolver / evaluator / cost path for both spellings
// — and casts chain left-associatively (`x::int8::int2` = `(x::int8)::int2`). A typmod rides on
// the type name exactly as in CAST (`x::numeric(10,2)`).
//
// Field selection follows PostgreSQL's **parens-required** rule: `.field` / `.*` applies ONLY to a
// **parenthesized** base — `(home).zip`, `(t.home).zip`, `(ROW(1,2)).f1` — and chains on a prior
// field access (`(c).a.b`). A bare `home.zip` / `t.home.zip` is a (multi-part) column reference,
// never field access (PG raises `42P01` for the unparenthesized form). So `.field` fires only when
// the primary started with `(` or after a previous `.field`; otherwise the `.` is left for the
// caller (a trailing `.field` on a bare name is then a syntax error, like PG). NB: a bare `a.b` is
// consumed as a single ExprQualifiedColumn by parseColumnRef inside parsePrimary.
func (p *parser) parsePostfix() (exprNode, error) {
	// Only a PARENTHESIZED primary is field-accessible (PG requires `(expr).field`). A subsequent
	// `.field` keeps the chain field-accessible (`(c).a.b`); a `::` cast does not.
	base0 := p.depth
	fieldAccessible := p.peek().Kind == tokLParen
	expr, err := p.parsePrimary()
	if err != nil {
		return exprNode{}, err
	}
	if p.pos == p.bareRowEnd {
		fieldAccessible = false
	}
	for {
		// each postfix `::`/`[…]`/`.field`/COLLATE wraps the base in one more AST level; deepen only
		// when a postfix actually follows (not on the terminating non-postfix token). COLLATE shares
		// this rung so it binds tighter than `||` and the comparisons (PG precedence).
		isCollate := p.peek().Kind == tokWord && p.peekKeyword() == "collate"
		isPostfix := p.peek().Kind == tokDoubleColon || p.peek().Kind == tokLBracket ||
			(p.peek().Kind == tokDot && fieldAccessible) || isCollate
		if !isPostfix {
			p.depth = base0
			return expr, nil
		}
		if err := p.deepen(); err != nil {
			return exprNode{}, err
		}
		switch {
		case isCollate:
			collatePos := p.here()
			p.advance() // COLLATE
			name, err := p.expectCollationName()
			if err != nil {
				return exprNode{}, err
			}
			expr = exprNode{Kind: exprCollate, Collate: &collateExpr{Inner: expr, Collation: name, CollatePos: collatePos}}
			fieldAccessible = false
		case p.peek().Kind == tokDoubleColon:
			castPos := p.here()
			p.advance()
			typePos := p.here()
			typeName, err := p.expectTypeName()
			if err != nil {
				return exprNode{}, err
			}
			typeMod, err := p.parseTypeModFor(&typeName)
			if err != nil {
				return exprNode{}, err
			}
			isArray, err := p.consumeArrayBrackets()
			if err != nil {
				return exprNode{}, err
			}
			if isArray {
				typeName += "[]"
			}
			expr = exprNode{Kind: exprCast, Cast: &castExpr{Inner: expr, TypeName: typeName, TypeMod: typeMod, CastPos: castPos, TypePos: typePos}}
			fieldAccessible = false
		// `base[..][..]` — array subscript (spec/design/array.md §6). Applies to ANY base (no parens
		// rule, unlike `.field`). Consecutive `[…]` brackets collect into ONE access (so `a[1][2]` is
		// a single multidim element read, not nested). Each spec is an index `[i]` or a slice `[m:n]`
		// (bounds optionally omitted). After a subscript a `.field` still needs parens (PG).
		case p.peek().Kind == tokLBracket:
			base := expr
			var subs []subscriptSpec
			for p.peek().Kind == tokLBracket {
				p.advance() // [
				// The lower bound / index is absent only before a `:` or `]` (`[:n]`, `[]`).
				var lower *exprNode
				if p.peek().Kind != tokColon && p.peek().Kind != tokRBracket {
					e, err := p.parseExpr()
					if err != nil {
						return exprNode{}, err
					}
					lower = &e
				}
				if p.peek().Kind == tokColon {
					p.advance() // :
					var upper *exprNode
					if p.peek().Kind != tokRBracket {
						e, err := p.parseExpr()
						if err != nil {
							return exprNode{}, err
						}
						upper = &e
					}
					if err := p.expect(tokRBracket); err != nil {
						return exprNode{}, err
					}
					subs = append(subs, subscriptSpec{IsSlice: true, Lower: lower, Upper: upper})
				} else {
					// Index form: a bare `[]` (no index, no colon) is a syntax error.
					if lower == nil {
						return exprNode{}, newError(SyntaxError, "array subscript requires an index")
					}
					if err := p.expect(tokRBracket); err != nil {
						return exprNode{}, err
					}
					subs = append(subs, subscriptSpec{Index: lower})
				}
			}
			expr = exprNode{Kind: exprSubscript, Base: &base, Subscripts: subs}
			fieldAccessible = false
		// `.field` / `.*` — composite field selection (spec/design/composite.md §S4),
		// parens-required: only on a parenthesized / chained-field base.
		case p.peek().Kind == tokDot && fieldAccessible:
			dot := p.pos
			p.advance()
			base := expr
			if p.peek().Kind == tokStar {
				expr = exprNode{Kind: exprFieldStar, Base: &base, StarPos: tokPos(p.pos)}
				p.advance()
				fieldAccessible = false // `.*` is terminal
			} else {
				if p.fieldBases != nil && base.Kind == exprColumn {
					p.fieldBases[p.pos] = parenthesizedName(p.tokens, dot-1)
				}
				field, err := p.expectIdentifier()
				if err != nil {
					return exprNode{}, err
				}
				expr = exprNode{Kind: exprFieldAccess, Base: &base, Field: field}
				// a field value may itself be composite → `(c).a.b` chains
			}
		default:
			// unreachable: the isPostfix precheck above already returned on a non-postfix token.
			p.depth = base0
			return expr, nil
		}
	}
}

// parsePrimary parses a parenthesized expression, CAST(...), a literal (integer,
// TRUE/FALSE, NULL), or a column reference.
func (p *parser) parsePrimary() (exprNode, error) {
	// Every word is legal as an identifier (§3), including spellings otherwise dispatched below
	// as literals or keyword-led expressions. Recognize the unambiguous `identifier.identifier`
	// shape first so a relation alias such as `null`, `cast`, or `case` remains usable.
	if p.atQualifiedColumnRef() {
		pos := p.here()
		qualifier, err := p.expectIdentifier()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokDot); err != nil {
			return exprNode{}, err
		}
		name, err := p.expectIdentifier()
		if err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprQualifiedColumn, Qualifier: qualifier, Column: name, Pos: pos}, nil
	}
	if p.peek().Kind == tokLParen {
		parenPos := p.here()
		parenTok := p.pos
		p.advance()
		// `(SELECT ...)` is a scalar subquery (grammar.md §26), disambiguated by a leading
		// `SELECT` (or a nested `WITH` — cte.md §7) after the `(`; otherwise a parenthesized expr.
		if p.atSubqueryStart() {
			q, err := p.parseSubquery()
			if err != nil {
				return exprNode{}, err
			}
			if err := p.expect(tokRParen); err != nil {
				return exprNode{}, err
			}
			return exprNode{Kind: exprScalarSubquery, Subquery: &q, Pos: parenPos}, nil
		}
		e, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		// `(a, b, …)` — the bare row constructor (composite.md §1), PostgreSQL's implicit `ROW`
		// spelling: two or more comma-separated expressions in parentheses. Identical to
		// `ROW(a, b, …)`; a single parenthesized expression stays a grouping.
		if p.peek().Kind == tokComma {
			items := []exprNode{e}
			for p.peek().Kind == tokComma {
				p.advance()
				next, err := p.parseExpr()
				if err != nil {
					return exprNode{}, err
				}
				items = append(items, next)
			}
			if err := p.expect(tokRParen); err != nil {
				return exprNode{}, err
			}
			p.bareRowEnd = p.pos
			p.bareRowStart = parenTok
			return exprNode{Kind: exprRow, RowItems: items, Pos: parenPos}, nil
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return e, nil
	}
	// EXISTS and ARRAY share the query lookahead, leaving ordinary names alone (§26).
	if kw := p.peekKeyword(); (kw == "exists" || kw == "array") && p.peekKindAt(1) == tokLParen && p.isQueryStartAtOffset(2) {
		pos := p.here()
		kind := exprExists
		if kw == "array" {
			kind = exprArraySubquery
		}
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		q, err := p.parseSubquery()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: kind, Subquery: &q, Pos: pos}, nil
	}
	// `ROW(e1, e2, …)` composite constructor (spec/design/composite.md §1). Recognized when ROW is
	// immediately followed by `(`, so `row` stays usable as a column / function name otherwise. The
	// bare `(a, b)` form is parsed with the parenthesized expression above.
	if p.peekKeyword() == "row" && p.peekKindAt(1) == tokLParen {
		rowPos := p.here()
		p.advance() // ROW
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		var items []exprNode
		if p.peek().Kind != tokRParen {
			for {
				e, err := p.parseExpr()
				if err != nil {
					return exprNode{}, err
				}
				items = append(items, e)
				tok := p.advance()
				if tok.Kind == tokComma {
					continue
				}
				if tok.Kind == tokRParen {
					break
				}
				return exprNode{}, newError(SyntaxError, fmt.Sprintf("expected ',' or ')', found %v", tok))
			}
		} else {
			p.advance() // the empty ROW() — consume ')'
		}
		return exprNode{Kind: exprRow, RowItems: items, Pos: rowPos}, nil
	}
	// ARRAY[e1, e2, …] list constructor (array.md §1).
	if p.peekKeyword() == "array" && p.peekKindAt(1) == tokLBracket {
		arrayPos := p.here()
		p.advance() // ARRAY
		if err := p.expect(tokLBracket); err != nil {
			return exprNode{}, err
		}
		var items []exprNode
		if p.peek().Kind != tokRBracket {
			for {
				e, err := p.parseExpr()
				if err != nil {
					return exprNode{}, err
				}
				items = append(items, e)
				tok := p.advance()
				if tok.Kind == tokComma {
					continue
				}
				if tok.Kind == tokRBracket {
					break
				}
				return exprNode{}, newError(SyntaxError, fmt.Sprintf("expected ',' or ']', found %v", tok))
			}
		} else {
			p.advance() // the empty ARRAY[] — consume ']'
		}
		return exprNode{Kind: exprArray, RowItems: items, Pos: arrayPos}, nil
	}
	if p.peekKeyword() == "cast" {
		castPos := p.here()
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		inner, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expectKeyword("as"); err != nil {
			return exprNode{}, err
		}
		typePos := p.here()
		typeName, err := p.expectTypeName()
		if err != nil {
			return exprNode{}, err
		}
		typeMod, err := p.parseTypeModFor(&typeName)
		if err != nil {
			return exprNode{}, err
		}
		isArray, err := p.consumeArrayBrackets()
		if err != nil {
			return exprNode{}, err
		}
		if isArray {
			typeName += "[]"
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: inner, TypeName: typeName, TypeMod: typeMod, CastPos: castPos, TypePos: typePos}, Pos: castPos}, nil
	}
	// EXTRACT(field FROM source) (grammar.md §50, timezones.md §9.2). Recognized only when `extract`
	// is immediately followed by `(`, so `extract` stays usable as a column / function name otherwise
	// (the one-token lookahead, §8). The field is an identifier (bare or quoted) or a string literal —
	// PostgreSQL's extract_arg — ASCII-lowercased, as the unit lookup folds it (timezones.md §9.6).
	if p.peekKeyword() == "extract" && p.peekKindAt(1) == tokLParen {
		extractPos := p.here()
		p.advance() // EXTRACT
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		var field string
		if p.peekKindAt(0) == tokStr {
			field = p.advance().Word
		} else if !isIdentKind(p.peekKindAt(0)) {
			return exprNode{}, newError(SyntaxError, "expected an EXTRACT field")
		} else {
			id, err := p.expectIdentifier()
			if err != nil {
				return exprNode{}, err
			}
			field = id
		}
		if err := p.expectKeyword("from"); err != nil {
			return exprNode{}, err
		}
		source, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprExtract, Extract: &extractExpr{Field: asciiLower(field), Source: source}, Pos: extractPos}, nil
	}
	// A typed string literal `type '...'` (grammar.md §36) — PostgreSQL's `type 'string'`, equal to
	// CAST('string' AS type) over a string-literal operand: ANY type-naming word immediately followed
	// by a string (`INTERVAL '1 day'`, `TIMESTAMP '...'`, `INTEGER '42'`, `BYTEA '\xDE'`, …).
	// Recognized only when the next token is a string — a one-token lookahead — so the word stays
	// usable as a column / function name otherwise. A word PostgreSQL reserves never heads one
	// (true/false/null are their own value literals; `CASE 'x' WHEN …` is a CASE), while a quoted
	// identifier always may. The type name is resolved (and the string coerced to it) at resolve;
	// unknown → 42704.
	// `char 'x'` / `character 'x'` / `national character 'x'` — the blank-padded typed literal. With
	// no length it is UNBOUNDED, CAST('x' AS bpchar) — PostgreSQL's ConstCharacter rule (bpchar.md
	// §1), unlike 'x'::char, which is char(1).
	if n := p.peekCharKeyword(); n > 0 && p.peekKindAt(n) == tokStr {
		typePos := p.here()
		for range n {
			p.advance()
		}
		pos := p.here()
		t := p.advance()
		lit := exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalText, Str: t.Word}, Pos: pos}
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: lit, TypeName: "bpchar", CastPos: typePos, TypePos: typePos}, Pos: pos}, nil
	}
	if t0 := p.peek(); isIdentKind(t0.Kind) && !isReservedWord(t0) && p.peekKindAt(1) == tokStr {
		typePos := p.here()
		name := p.advance().Word // the named type (folded or quoted; resolved byte-exactly)
		if err := rejectTimetz(name); err != nil {
			return exprNode{}, err
		}
		pos := p.here()
		t := p.advance()
		// `INTERVAL '…' DAY TO SECOND` — a trailing field qualifier makes the literal
		// `CAST('…' AS interval DAY TO SECOND)` (PostgreSQL's ConstInterval Sconst opt_interval,
		// interval.md §6.1).
		if name == "interval" {
			tm, err := p.parseIntervalQualifier()
			if err != nil {
				return exprNode{}, err
			}
			if tm != nil {
				lit := exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalText, Str: t.Word}, Pos: pos}
				return exprNode{Kind: exprCast, Cast: &castExpr{Inner: lit, TypeName: name, TypeMod: tm, CastPos: typePos, TypePos: typePos}, Pos: pos}, nil
			}
		}
		return exprNode{Kind: exprTypedLiteral, TypeLitName: name, TypeLitText: t.Word, TypeLitPos: typePos, Pos: pos}, nil
	}
	// A typed string literal with a type modifier, `type(args…) '…'` (grammar.md §36) —
	// PostgreSQL's `ConstInterval '(' Iconst ')' Sconst` and `func_name '(' func_arg_list ')' Sconst`:
	// `INTERVAL(2) '1.2345'`, `NUMERIC(5,2) '1.239'`, `TIMESTAMP(1) '…'`, `VARCHAR(2) 'abc'`. It is
	// CAST('…' AS type(args…)) over a string-literal operand.
	if n := p.typmodLiteralLookahead(); n > 0 {
		typePos := p.here()
		isChar := p.peekCharKeyword() == 1
		name := p.advance().Word
		if isChar {
			// `char(3) 'x'` — the bare keyword spells bpchar (bpchar.md §1).
			name = "bpchar"
		}
		if err := rejectTimetz(name); err != nil {
			return exprNode{}, err
		}
		tm, err := p.parseTypeMod(name)
		if err != nil {
			return exprNode{}, err
		}
		// `TIMESTAMP(3) WITH TIME ZONE '…'` / `TIME(3) WITHOUT TIME ZONE '…'` (grammar.md §36): the
		// zone suffix renames the type to its two-word alias.
		if name == "timestamp" || name == "time" {
			if with, ok := p.consumeTimeZoneSuffix(); ok {
				if name, err = datetimeAlias(name, with); err != nil {
					return exprNode{}, err
				}
			}
		}
		pos := p.here()
		t := p.advance()
		lit := exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalText, Str: t.Word}, Pos: pos}
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: lit, TypeName: name, TypeMod: tm, CastPos: typePos, TypePos: typePos}, Pos: pos}, nil
	}
	// `char varying 'x'` / `nchar varying 'x'` / `national char[acter] varying 'x'` — varchar typed
	// literals (bpchar.md §1), read by expectTypeName.
	if n := p.peekCharKeyword(); n > 0 && p.peekKeywordAt(n) == "varying" && p.peekKindAt(n+1) == tokStr {
		typePos := p.here()
		name, err := p.expectTypeName()
		if err != nil {
			return exprNode{}, err
		}
		pos := p.here()
		t := p.advance()
		return exprNode{Kind: exprTypedLiteral, TypeLitName: name, TypeLitText: t.Word, TypeLitPos: typePos, Pos: pos}, nil
	}
	// Multi-word typed literals (types.md §2/§15, grammar.md §14).
	if (((p.peekKeyword() == "character" && p.peekKeywordAt(1) == "varying") ||
		(p.peekKeyword() == "double" && p.peekKeywordAt(1) == "precision")) && p.peekKindAt(2) == tokStr) ||
		(p.atTimestampTimeZone() && p.peekKindAt(4) == tokStr) {
		typePos := p.here()
		name, err := p.expectTypeName()
		if err != nil {
			return exprNode{}, err
		}
		pos := p.here()
		t := p.advance()
		return exprNode{Kind: exprTypedLiteral, TypeLitName: name, TypeLitText: t.Word, TypeLitPos: typePos, Pos: pos}, nil
	}
	// The SQL/JSON query functions `JSON_EXISTS` / `JSON_VALUE` / `JSON_QUERY` (json-sql-functions.md
	// §5, S2) — keyword-led primaries with sub-clauses. Recognized by the function keyword immediately
	// followed by `(`.
	if kw := p.peekKeyword(); (kw == "json_exists" || kw == "json_value" || kw == "json_query") && p.peekKindAt(1) == tokLParen {
		kwPos := p.here()
		p.advance() // the function keyword
		p.advance() // (
		ctx, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		// `FORMAT JSON` after the context item is accepted (and ignored — a text/json/jsonb context is
		// coerced to jsonb regardless).
		p.skipFormatJSON()
		if err := p.expect(tokComma); err != nil {
			return exprNode{}, err
		}
		path, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		passing, err := p.parseJSONPassing()
		if err != nil {
			return exprNode{}, err
		}
		var expr exprNode
		switch kw {
		case "json_exists":
			onError, err := p.parseJSONOnErrorOnly()
			if err != nil {
				return exprNode{}, err
			}
			expr = exprNode{Kind: exprJsonExists, JsonExists: &jsonExistsExpr{Ctx: ctx, Path: path, Passing: passing, OnError: onError}}
		case "json_value":
			returning, err := p.parseJSONReturning()
			if err != nil {
				return exprNode{}, err
			}
			onEmpty, onError, err := p.parseJSONOnClauses()
			if err != nil {
				return exprNode{}, err
			}
			expr = exprNode{Kind: exprJsonValue, JSONValue: &jsonValueExpr{Ctx: ctx, Path: path, Passing: passing, Returning: returning, OnEmpty: onEmpty, OnError: onError}}
		default: // json_query
			returning, err := p.parseJSONReturning()
			if err != nil {
				return exprNode{}, err
			}
			wrapper, keepQuotes, err := p.parseJSONWrapperQuotes()
			if err != nil {
				return exprNode{}, err
			}
			onEmpty, onError, err := p.parseJSONOnClauses()
			if err != nil {
				return exprNode{}, err
			}
			expr = exprNode{Kind: exprJsonQuery, JsonQuery: &jsonQueryExpr{Ctx: ctx, Path: path, Passing: passing, Returning: returning, Wrapper: wrapper, KeepQuotes: keepQuotes, OnEmpty: onEmpty, OnError: onError}}
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		expr.Pos = kwPos
		return expr, nil
	}
	// `JSON(expr [(WITH|WITHOUT) UNIQUE [KEYS]])` — the SQL/JSON JSON() constructor
	// (json-sql-functions.md §5). Distinguished from the `json '...'` typed literal (handled above, a
	// string follows) and a generic call by being the JSON keyword immediately followed by `(`.
	if p.peekKeyword() == "json" && p.peekKindAt(1) == tokLParen {
		jsonPos := p.here()
		p.advance() // JSON
		p.advance() // (
		operand, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		uniqueKeys := false
		if kw := p.peekKeyword(); (kw == "with" || kw == "without") && p.peekKeywordAt(1) == "unique" {
			p.advance() // WITH / WITHOUT
			p.advance() // UNIQUE
			if p.peekKeyword() == "keys" {
				p.advance() // KEYS (optional)
			}
			uniqueKeys = kw == "with"
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprJsonCtor, JsonCtorOf: &jsonCtorExpr{Operand: operand, UniqueKeys: uniqueKeys}, Pos: jsonPos}, nil
	}
	// `COALESCE(a, b, …)` — the first-non-NULL conditional (grammar.md §51). Recognized only when
	// COALESCE is immediately followed by `(` (the JSON(/EXTRACT( one-token lookahead), so the
	// word stays usable as a column name. At least one argument (an empty list is 42601 —
	// PostgreSQL's grammar has no empty form).
	if p.peekKeyword() == "coalesce" && p.peekKindAt(1) == tokLParen {
		coalescePos := p.here()
		p.advance() // COALESCE
		p.advance() // (
		if p.peek().Kind == tokRParen {
			return exprNode{}, newError(SyntaxError, "COALESCE requires at least one argument")
		}
		var args []exprNode
		for {
			arg, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			args = append(args, arg)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance() // ,
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprCoalesce, Coalesce: args, Pos: coalescePos}, nil
	}
	// `GREATEST(a, b, …)` / `LEAST(a, b, …)` — the variadic max/min (grammar.md §52). Recognized
	// only when the keyword is immediately followed by `(` (the same one-token lookahead), so the
	// words stay usable as column names. At least one argument (an empty list is 42601 —
	// PostgreSQL's grammar has no empty form).
	if kw := p.peekKeyword(); (kw == "greatest" || kw == "least") && p.peekKindAt(1) == tokLParen {
		greatest := kw == "greatest"
		glPos := p.here()
		p.advance() // GREATEST / LEAST
		p.advance() // (
		if p.peek().Kind == tokRParen {
			if greatest {
				return exprNode{}, newError(SyntaxError, "GREATEST requires at least one argument")
			}
			return exprNode{}, newError(SyntaxError, "LEAST requires at least one argument")
		}
		var args []exprNode
		for {
			arg, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			args = append(args, arg)
			if p.peek().Kind != tokComma {
				break
			}
			p.advance() // ,
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprGreatestLeast, GreatestLeast: args, Greatest: greatest, Pos: glPos}, nil
	}
	// `NULLIF(a, b)` — NULL when a = b, else a (grammar.md §58). Recognized only when NULLIF is
	// immediately followed by `(` (the same one-token lookahead), so the word stays usable as a
	// column name. Exactly two arguments: any other count is 42601, as in PostgreSQL's grammar.
	if p.peekKeyword() == "nullif" && p.peekKindAt(1) == tokLParen {
		nullifPos := p.here()
		p.advance() // NULLIF
		p.advance() // (
		a, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokComma); err != nil {
			return exprNode{}, err
		}
		b, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprNullIf, NullIf: []exprNode{a, b}, Pos: nullifPos}, nil
	}
	if p.peekKeyword() == "case" {
		casePos := p.here()
		p.advance()
		// Simple form has an operand between CASE and the first WHEN; the searched form starts
		// directly with WHEN (grammar.md §23).
		var operand *exprNode
		if p.peekKeyword() != "when" {
			op, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			operand = &op
		}
		var whens []caseWhen
		for p.peekKeyword() == "when" {
			whenPos := p.here()
			p.advance()
			cond, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			if err := p.expectKeyword("then"); err != nil {
				return exprNode{}, err
			}
			res, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			whens = append(whens, caseWhen{Cond: cond, Result: res, Pos: whenPos})
		}
		if len(whens) == 0 {
			return exprNode{}, newError(SyntaxError, "CASE requires at least one WHEN clause")
		}
		var els *exprNode
		if p.peekKeyword() == "else" {
			p.advance()
			e, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			els = &e
		}
		if err := p.expectKeyword("end"); err != nil {
			return exprNode{}, err
		}
		return exprNode{Kind: exprCase, Case: &caseExpr{Operand: operand, Whens: whens, Els: els}, Pos: casePos}, nil
	}
	t := p.peek()
	// The primary token's character position (spec/design/error-fields.md §10.2).
	here := p.here()
	switch {
	case t.Kind == tokParam:
		return exprNode{Kind: exprParam, Param: p.advance().Int, Pos: here}, nil
	case t.Kind == tokInt:
		lit := intLiteral(p.advance().Int, false)
		return exprNode{Kind: exprLiteral, Literal: &lit, Pos: here}, nil
	case t.Kind == tokDecimal:
		p.advance()
		return exprNode{Kind: exprLiteral, Literal: &literal{
			Kind: literalDecimal, Dec: decimalFromDigitsScale(false, t.Word, uint32(t.Int)),
		}, Pos: here}, nil
	case t.Kind == tokStr:
		p.advance()
		return exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalText, Str: t.Word}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "null":
		p.advance()
		return exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "true":
		p.advance()
		return exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalBool, Bool: true}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "false":
		p.advance()
		return exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalBool, Bool: false}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "current_time":
		// `CURRENT_TIME[(p)]` returns `time with time zone`, which jed does not implement
		// (spec/design/time.md §8): 0A000 in every spelling.
		return exprNode{}, newError(FeatureNotSupported,
			"CURRENT_TIME is not supported (it returns time with time zone); use LOCALTIME")
	case t.Kind == tokWord && (t.Word == "current_timestamp" || t.Word == "localtimestamp" || t.Word == "localtime") &&
		p.peekKindAt(1) == tokLParen && p.peekKindAt(2) == tokInt && p.peekKindAt(3) == tokRParen:
		// `CURRENT_TIMESTAMP(p)` / `LOCALTIMESTAMP(p)` / `LOCALTIME(p)` — the precision forms
		// (functions.md §12, time.md §8): a cast of the clock call to `timestamptz(p)` /
		// `timestamp(p)` / `time(p)`, PostgreSQL's AdjustTimestampForTypmod on the value.
		fn, typeName := "localtime", "time"
		switch t.Word {
		case "current_timestamp":
			fn, typeName = "now", "timestamptz"
		case "localtimestamp":
			fn, typeName = "localtimestamp", "timestamp"
		}
		p.advance() // keyword
		tm, err := p.parseTypeMod(typeName)
		if err != nil {
			return exprNode{}, err
		}
		call := exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: fn}, Pos: here}
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: call, TypeName: typeName, TypeMod: tm, CastPos: here, TypePos: here}, Pos: here}, nil
	case t.Kind == tokWord && (t.Word == "localtime" || t.Word == "localtimestamp") &&
		!(p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokLParen):
		// `LOCALTIME` / `LOCALTIMESTAMP` — the bare SQL keywords, desugared to the localtime() /
		// localtimestamp() catalog functions like CURRENT_DATE (functions.md §12, time.md §8). A
		// following `(` is the explicit call spelling, which jed also resolves.
		p.advance()
		return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: t.Word}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "current_timestamp" &&
		!(p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokLParen):
		// `current_timestamp` — the SQL-standard bare keyword (no parens), reserved like the value
		// literals above. Pure sugar: desugar to a `now()` call so resolution / execution / cost /
		// volatility are entirely shared (spec/design/functions.md §12). Not fired when followed by
		// `(` (a precision typmod, deferred) so that form resolves normally (42883).
		p.advance()
		return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: "now"}, Pos: here}, nil
	case t.Kind == tokWord && t.Word == "current_date" &&
		!(p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokLParen):
		// `current_date` — the SQL-standard bare keyword, desugared to the current_date() catalog
		// function (functions.md §12, date.md §6). Unlike current_timestamp there is no typmod
		// form; a following `(` is the explicit call spelling, which jed also resolves (PG rejects
		// it as a syntax error — a documented jed-lenient divergence, catalog.toml).
		p.advance()
		return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: "current_date"}, Pos: here}, nil
	case isIdentKind(t.Kind):
		// Function call: an identifier IMMEDIATELY followed by "(" is a call (the engine's
		// first call syntax — grammar.md §17). The one-token lookahead keeps function names
		// non-reserved (a column may be named `count`); a qualified name is never a call. Only
		// aggregates resolve (42883 otherwise).
		if p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokLParen {
			return p.parseFunctionCall()
		}
		pos := p.here()
		qualifier, name, err := p.parseColumnRef()
		if err != nil {
			return exprNode{}, err
		}
		if qualifier != "" {
			return exprNode{Kind: exprQualifiedColumn, Qualifier: qualifier, Column: name, Pos: pos}, nil
		}
		return exprNode{Kind: exprColumn, Column: name, Pos: pos}, nil
	default:
		return exprNode{}, newError(SyntaxError, "expected an expression")
	}
}

// parseFunctionCall parses
// `function_call ::= identifier "(" ( "*" | function_arg ("," function_arg)* )? ")"` and
// `function_arg ::= ( identifier "=>" )? expr` — the shared aggregate/scalar call syntax
// (grammar.md §17). COUNT(*) is the star form; the argument list may be empty (a function whose
// parameters all DEFAULT, e.g. make_interval()); otherwise it is a comma-separated list of
// positional and/or NAMED (name => value) arguments. A positional argument may not follow a named
// one (42601). ArgNames stays nil when every argument is positional. DISTINCT inside the parens is
// deferred (rejected 42601). Resolution checks per-function arity and fills defaults.
func (p *parser) parseFunctionCall() (exprNode, error) {
	// An UNQUOTED `position` is only the SQL special form `POSITION(sub IN s)`.
	if p.peekKeyword() == "position" {
		return p.parsePositionForm()
	}
	// An UNQUOTED `trim` is only the SQL special form.
	if p.peekKeyword() == "trim" {
		return p.parseTrimForm()
	}
	// An UNQUOTED `substring` / `overlay` admits its SQL special form after the first argument
	// (below).
	substringForm := p.peekKeyword() == "substring"
	overlayForm := p.peekKeyword() == "overlay"
	pos := p.here()
	name, err := p.expectIdentifier()
	if err != nil {
		return exprNode{}, err
	}
	if err := p.expect(tokLParen); err != nil {
		return exprNode{}, err
	}
	fc := &funcCallExpr{Name: name}
	// A leading DISTINCT (`COUNT(DISTINCT x)`, aggregates.md §5) folds only the distinct argument
	// values. It is not reserved, but here — right after `(` — it is always the modifier.
	// `DISTINCT *` and `DISTINCT )` (no argument) are both 42601 syntax errors (PG); the resolver
	// rejects DISTINCT on a non-aggregate (42809) or a window function (0A000).
	if p.peekKeyword() == "distinct" {
		p.advance()
		if p.peek().Kind == tokStar {
			return exprNode{}, newError(SyntaxError, "DISTINCT cannot be used with *")
		}
		if p.peek().Kind == tokRParen {
			return exprNode{}, newError(SyntaxError, "DISTINCT requires an aggregate argument")
		}
		fc.Distinct = true
	}
	anyNamed := false
	switch {
	case p.peek().Kind == tokStar:
		p.advance()
		fc.Star = true
	case p.peek().Kind == tokRParen:
		// Empty argument list (make_interval()) — leave Args/ArgNames empty.
	default:
		var names []*string
		for {
			// The final argument may be `VARIADIC expr` (grammar.md §17, array-functions.md §12):
			// the array is passed directly to a variadic parameter. VARIADIC is a plain keyword
			// (not reserved) recognized only at the start of an argument; once seen, no further
			// argument may follow (42601) and it does not combine with a name.
			if p.peekKeyword() == "variadic" {
				p.advance()
				fc.Variadic = true
				arg, err := p.parseExpr()
				if err != nil {
					return exprNode{}, err
				}
				fc.Args = append(fc.Args, &arg)
				names = append(names, nil)
				if p.peekKeyword() == "order" {
					keys, err := p.parseAggOrderBy()
					if err != nil {
						return exprNode{}, err
					}
					fc.AggOrder = keys
					break
				}
				// A VARIADIC argument must be the last (PostgreSQL, 42601).
				if p.peek().Kind == tokComma {
					return exprNode{}, newError(SyntaxError, "VARIADIC argument must be the last argument")
				}
				break
			}
			// A named argument is `identifier "=>" expr` (grammar.md §17); a two-token lookahead
			// (word then "=>") distinguishes it from a bare expr that starts with an identifier.
			var argName *string
			if isIdentKind(p.peek().Kind) && p.peekKindAt(1) == tokFatArrow {
				nm, err := p.expectIdentifier()
				if err != nil {
					return exprNode{}, err
				}
				if err := p.expect(tokFatArrow); err != nil {
					return exprNode{}, err
				}
				anyNamed = true
				argName = &nm
			} else if anyNamed {
				// A positional argument may not follow a named one (PostgreSQL, 42601).
				return exprNode{}, newError(SyntaxError, "positional argument cannot follow named argument")
			}
			arg, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			fc.Args = append(fc.Args, &arg)
			names = append(names, argName)
			// `SUBSTRING(x FROM s [FOR l])` / `SUBSTRING(x FOR l [FROM s])` (grammar.ebnf
			// `substring_expr`, string-functions.md §4): a FROM/FOR keyword after the first
			// positional argument selects the special form.
			if substringForm && argName == nil && !fc.Distinct && len(fc.Args) == 1 {
				if kw := p.peekKeyword(); kw == "from" || kw == "for" || kw == "similar" {
					return p.parseSubstringTail(name, arg, pos)
				}
			}
			// `OVERLAY(s PLACING r FROM start [FOR count])` (grammar.ebnf `overlay_expr`,
			// string-functions.md §3): a PLACING keyword after the first positional argument
			// selects the special form.
			if overlayForm && argName == nil && !fc.Distinct && len(fc.Args) == 1 && p.peekKeyword() == "placing" {
				return p.parseOverlayTail(name, arg, pos)
			}
			// A trailing in-aggregate ORDER BY (`json_agg(x ORDER BY y)` — aggregates.md §22) ends the
			// argument list. The resolver rejects it on a non-aggregate (42809) or a window call (0A000).
			if p.peekKeyword() == "order" {
				keys, err := p.parseAggOrderBy()
				if err != nil {
					return exprNode{}, err
				}
				fc.AggOrder = keys
				break
			}
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
		}
		// Keep ArgNames nil unless a name appeared (the all-positional sentinel — §8).
		if anyNamed {
			fc.ArgNames = names
		}
	}
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, err
	}
	// A trailing WITHIN GROUP (ORDER BY <key>) marks an ordered-set aggregate (mode /
	// percentile_cont / percentile_disc — aggregates.md §13). It comes between the argument list and
	// any FILTER / OVER (PG order). WITHIN/GROUP are not reserved; right after the call's `)` they are
	// always the clause. The order key is a general expression (`ORDER BY a + b`) classified with
	// allowOrdinal OFF, so a bare integer is a constant (not an ordinal), matching PostgreSQL; the
	// resolver enforces exactly one key (42883) and the per-name rules.
	if p.peekKeyword() == "within" {
		// The in-aggregate ORDER BY and WITHIN GROUP both order the aggregated input; PostgreSQL
		// rejects the pair in its grammar (42601).
		if fc.AggOrder != nil {
			return exprNode{}, newError(SyntaxError, "cannot use multiple ORDER BY clauses with WITHIN GROUP")
		}
		p.advance()
		if err := p.expectKeyword("group"); err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		if p.peekKeyword() != "order" {
			return exprNode{}, newError(SyntaxError, "WITHIN GROUP requires an ORDER BY clause")
		}
		p.advance()
		if err := p.expectKeyword("by"); err != nil {
			return exprNode{}, err
		}
		keys := []orderKey{}
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			collation, descending, nullsFirst, err := p.parseSortSuffix()
			if err != nil {
				return exprNode{}, err
			}
			keys = append(keys, classifyOrderKey(expr, collation, descending, nullsFirst, false))
			if p.peek().Kind == tokComma {
				p.advance()
				continue
			}
			break
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		fc.WithinGroup = keys
	}
	// A trailing FILTER (WHERE cond) restricts which input rows feed THIS aggregate
	// (aggregates.md §11). PG syntax: `agg(args) FILTER (WHERE cond) [OVER (...)]` — FILTER binds to
	// the aggregate and precedes any OVER. FILTER is not reserved, but right after the call's `)` it
	// is always the modifier (PG: `count(*) filter` with no `(` is a syntax error, not an alias). The
	// resolver rejects FILTER on a non-aggregate (42809) or a window function (0A000), an aggregate
	// inside cond (42803), and a non-boolean cond (42804).
	if p.peekKeyword() == "filter" {
		p.advance()
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		if p.peekKeyword() != "where" {
			return exprNode{}, newError(SyntaxError, "FILTER requires a WHERE clause")
		}
		p.advance()
		cond, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		fc.Filter = &cond
	}
	// A trailing OVER (...) turns the call into a window-function call (spec/design/window.md,
	// grammar.ebnf `over_clause`). The inline OVER ( [PARTITION BY cols] [ORDER BY ...] ) form is
	// parsed here; a named window `OVER name` (the WINDOW clause — window.md §5) sets OverName and
	// returns early, desugared to its definition (into Over) before resolution.
	if p.peekKeyword() == "over" {
		p.advance()
		// `OVER name` references a named window (the WINDOW clause — window.md §5); `OVER (...)`
		// is an inline definition. A named reference is desugared to its definition at resolve.
		if p.peek().Kind != tokLParen {
			oname, err := p.expectIdentifier()
			if err != nil {
				return exprNode{}, err
			}
			fc.OverName = oname
			return exprNode{Kind: exprFuncCall, FuncCall: fc, Pos: pos}, nil
		}
		if err := p.expect(tokLParen); err != nil {
			return exprNode{}, err
		}
		// `[base] [PARTITION BY cols] [ORDER BY …] [frame]` — the shared definition body. A leading
		// base-window name (window.md §5) extends a named window; merged at resolve.
		def, err := p.parseWindowDefinition()
		if err != nil {
			return exprNode{}, err
		}
		if err := p.expect(tokRParen); err != nil {
			return exprNode{}, err
		}
		fc.Over = &def
	}
	return exprNode{Kind: exprFuncCall, FuncCall: fc, Pos: pos}, nil
}

// parseWindowFrame parses an optional window frame clause `{ROWS|RANGE|GROUPS} frame_extent
// [EXCLUDE …]` (spec/design/window.md §6, grammar.ebnf `frame_clause`). A single bound is the
// START (END = CURRENT ROW). EXCLUDE is rejected 0A000 in S4. Returns nil when no frame keyword
// is present (the default frame).
func (p *parser) parseWindowFrame() (*windowFrame, error) {
	var mode frameMode
	switch p.peekKeyword() {
	case "rows":
		mode = frameRows
	case "range":
		mode = frameRange
	case "groups":
		mode = frameGroups
	default:
		return nil, nil
	}
	p.advance()
	var start, end frameBound
	if p.peekKeyword() == "between" {
		p.advance()
		s, err := p.parseFrameBound()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("and"); err != nil {
			return nil, err
		}
		e, err := p.parseFrameBound()
		if err != nil {
			return nil, err
		}
		start, end = s, e
	} else {
		// A single bound is the frame START; the END defaults to CURRENT ROW. PostgreSQL rejects the
		// two impossible single-bound forms here, with their own messages (window.md §6, 42P20).
		s, err := p.parseFrameBound()
		if err != nil {
			return nil, err
		}
		if s.Kind == frameUnboundedFollowing {
			return nil, newError(WindowingError, "frame start cannot be UNBOUNDED FOLLOWING")
		}
		if s.Kind == frameFollowing {
			return nil, newError(WindowingError, "frame starting from following row cannot end with current row")
		}
		start, end = s, frameBound{Kind: frameCurrentRow}
	}
	exclude, err := p.parseFrameExclusion()
	if err != nil {
		return nil, err
	}
	return &windowFrame{Mode: mode, Start: start, End: end, Exclude: exclude}, nil
}

// parseFrameExclusion parses an optional `EXCLUDE { CURRENT ROW | GROUP | TIES | NO OTHERS }` clause
// (spec/design/window.md §6); absent → FrameExcludeNoOthers (drop nothing).
func (p *parser) parseFrameExclusion() (frameExclusion, error) {
	if p.peekKeyword() != "exclude" {
		return frameExcludeNoOthers, nil
	}
	p.advance()
	switch p.peekKeyword() {
	case "current":
		p.advance()
		if err := p.expectKeyword("row"); err != nil {
			return 0, err
		}
		return frameExcludeCurrentRow, nil
	case "group":
		p.advance()
		return frameExcludeGroup, nil
	case "ties":
		p.advance()
		return frameExcludeTies, nil
	case "no":
		p.advance()
		if err := p.expectKeyword("others"); err != nil {
			return 0, err
		}
		return frameExcludeNoOthers, nil
	default:
		return 0, newError(SyntaxError, "expected CURRENT ROW, GROUP, TIES, or NO OTHERS after EXCLUDE")
	}
}

// parseFrameBound parses one frame bound: `UNBOUNDED PRECEDING|FOLLOWING`, `CURRENT ROW`, or
// `expr PRECEDING|FOLLOWING` (spec/design/window.md §6).
func (p *parser) parseFrameBound() (frameBound, error) {
	switch p.peekKeyword() {
	case "unbounded":
		p.advance()
		switch p.peekKeyword() {
		case "preceding":
			p.advance()
			return frameBound{Kind: frameUnboundedPreceding}, nil
		case "following":
			p.advance()
			return frameBound{Kind: frameUnboundedFollowing}, nil
		default:
			return frameBound{}, newError(SyntaxError, "expected PRECEDING or FOLLOWING after UNBOUNDED")
		}
	case "current":
		p.advance()
		if err := p.expectKeyword("row"); err != nil {
			return frameBound{}, err
		}
		return frameBound{Kind: frameCurrentRow}, nil
	default:
		e, err := p.parseExpr()
		if err != nil {
			return frameBound{}, err
		}
		switch p.peekKeyword() {
		case "preceding":
			p.advance()
			return frameBound{Kind: framePreceding, Offset: e}, nil
		case "following":
			p.advance()
			return frameBound{Kind: frameFollowing, Offset: e}, nil
		default:
			return frameBound{}, newError(SyntaxError, "expected PRECEDING or FOLLOWING in frame bound")
		}
	}
}

// parseWindowOrderBy parses an OVER clause's optional `ORDER BY <key> ("," <key>)*` and returns the
// keys (nil when absent). Unlike the query parseOrderBy (column references only), each key is a
// general expression (`ORDER BY a + b`, `ORDER BY sum(x)`) followed by the shared sort suffix. A
// COLLATE binds tighter than the comparison/arithmetic that could appear in a key, so parseExpr
// already absorbs an inline `expr COLLATE "x"`; the trailing COLLATE here is the sort-key collation
// (the same two-level reading the query ORDER BY uses on a bare column). spec/design/window.md §5.1.
func (p *parser) parseWindowOrderBy() ([]windowOrderKey, error) {
	if p.peekKeyword() != "order" {
		return nil, nil
	}
	p.advance()
	if err := p.expectKeyword("by"); err != nil {
		return nil, err
	}
	var order []windowOrderKey
	for {
		expr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		collation, descending, nullsFirst, err := p.parseSortSuffix()
		if err != nil {
			return nil, err
		}
		order = append(order, windowOrderKey{Expr: expr, Collation: collation, Descending: descending, NullsFirst: nullsFirst})
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	return order, nil
}

// parseColumnRef parses `column_ref ::= identifier ("." identifier)?` — a bare column name, or
// a qualified `rel.col` (the "." is TokDot). Returns (qualifier, name); qualifier is "" for a
// bare column (spec/grammar/grammar.ebnf `column_ref`, grammar.md §15).
func (p *parser) parseColumnRef() (string, string, error) {
	first, err := p.expectIdentifier()
	if err != nil {
		return "", "", err
	}
	if p.peek().Kind == tokDot {
		p.advance()
		second, err := p.expectIdentifier()
		if err != nil {
			return "", "", err
		}
		return first, second, nil
	}
	return "", first, nil
}

// atQualifiedColumnRef reports the exact `identifier "." identifier` shape. It is used by
// expression disambiguation so a keyword-spelled relation label wins over the keyword's literal,
// unary, or keyword-led primary meaning (spec/design/grammar.md §3).
func (p *parser) atQualifiedColumnRef() bool {
	return isIdentKind(p.peekKindAt(0)) && p.peekKindAt(1) == tokDot && isIdentKind(p.peekKindAt(2))
}

// parseQualifiedTableName parses `qualified_table ::= (identifier ".")? identifier` in DML-target
// position (attached-databases.md §3): an optional database qualifier followed by the table name.
// Returns (db, name) where db is nil for a bare (implicit-scope) name. The FROM-position analogue is
// inlined in parseTableRef (which must also disambiguate the function / derived-table forms).
func (p *parser) parseQualifiedTableName() (*string, string, error) {
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, "", err
	}
	if p.peek().Kind == tokDot {
		p.advance() // .
		tbl, err := p.expectIdentifier()
		if err != nil {
			return nil, "", err
		}
		q := name
		return &q, tbl, nil
	}
	return nil, name, nil
}

// parseSubstringTail parses the tail of the SQL special form `SUBSTRING(x FROM s [FOR l])` /
// `SUBSTRING(x FOR l [FROM s])` (grammar.ebnf `substring_expr`), the cursor on FROM or FOR. It
// desugars to the ordinary call `substring(x, s[, l])` — PostgreSQL's rewrite — with a FOR-only form
// starting at 1. No FILTER / OVER may follow (the form is not a function application).
func (p *parser) parseSubstringTail(name string, source exprNode, pos srcPos) (exprNode, error) {
	var start, count *exprNode
	// `SUBSTRING(x SIMILAR p ESCAPE e)` is `substring(x, p, e)` (regex.md §8f); ESCAPE is required,
	// as in PostgreSQL.
	if p.peekKeyword() == "similar" {
		p.advance()
		e, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		start = &e
		if err := p.expectKeyword("escape"); err != nil {
			return exprNode{}, err
		}
		c, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		count = &c
	} else if p.peekKeyword() == "from" {
		p.advance()
		e, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		start = &e
		if p.peekKeyword() == "for" {
			p.advance()
			c, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			count = &c
		}
	} else {
		if err := p.expectKeyword("for"); err != nil {
			return exprNode{}, err
		}
		c, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		count = &c
		if p.peekKeyword() == "from" {
			p.advance()
			e, err := p.parseExpr()
			if err != nil {
				return exprNode{}, err
			}
			start = &e
		}
	}
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, err
	}
	if start == nil {
		start = &exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalInt, Int: 1}}
	}
	args := []*exprNode{&source, start}
	if count != nil {
		args = append(args, count)
	}
	return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: name, Args: args}, Pos: pos}, nil
}

// parsePositionForm parses the SQL special form `POSITION(substring IN string)` (grammar.ebnf
// `position_expr`, string-functions.md §3), the cursor on the unquoted `position`. It desugars to the
// ordinary call `position(string, substring)` — PostgreSQL's rewrite, arguments swapped. Each operand
// is an "any other operator" (parseConcat) expression, so the operand's own IN is never taken as an
// IN predicate; anything else after the first operand (a comma) is 42601, as in PostgreSQL.
func (p *parser) parsePositionForm() (exprNode, error) {
	pos := p.here()
	name, err := p.expectIdentifier()
	if err != nil {
		return exprNode{}, err
	}
	if err := p.expect(tokLParen); err != nil {
		return exprNode{}, err
	}
	if err := p.deepen(); err != nil {
		return exprNode{}, err
	}
	sub, err := p.parseConcat()
	if err != nil {
		return exprNode{}, err
	}
	if err := p.expectKeyword("in"); err != nil {
		return exprNode{}, err
	}
	str, err := p.parseConcat()
	if err != nil {
		return exprNode{}, err
	}
	p.undeepen()
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, err
	}
	return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: name, Args: []*exprNode{&str, &sub}}, Pos: pos}, nil
}

// parseTrimForm parses the SQL special form `TRIM([BOTH | LEADING | TRAILING] [chars] FROM s)` and its
// comma forms (grammar.ebnf `trim_expr`, grammar.md §67), the cursor on the unquoted `trim`. It
// desugars to the ordinary call `btrim` / `ltrim` / `rtrim`, the trimmed characters after the
// arguments that follow FROM — PostgreSQL's rewrite. BOTH / LEADING / TRAILING are the side only
// directly after the `(`. No FILTER / OVER may follow (the form is not a function application).
func (p *parser) parseTrimForm() (exprNode, error) {
	pos := p.here()
	p.advance() // TRIM
	if err := p.expect(tokLParen); err != nil {
		return exprNode{}, err
	}
	name := "btrim"
	switch p.peekKeyword() {
	case "both":
		p.advanceSyntaxWord()
	case "leading":
		p.advanceSyntaxWord()
		name = "ltrim"
	case "trailing":
		p.advanceSyntaxWord()
		name = "rtrim"
	}
	var chars *exprNode
	var args []*exprNode
	if p.peekKeyword() != "from" {
		first, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		if p.peekKeyword() == "from" {
			chars = &first
		} else {
			args = append(args, &first)
		}
	}
	if len(args) == 0 {
		p.advanceSyntaxWord() // FROM
		first, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		args = append(args, &first)
	}
	for p.peek().Kind == tokComma {
		p.advance()
		next, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		args = append(args, &next)
	}
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, err
	}
	if chars != nil {
		args = append(args, chars)
	}
	return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: name, Args: args}, Pos: pos}, nil
}

// parseOverlayTail parses the tail of the SQL special form `OVERLAY(s PLACING r FROM start [FOR
// count])` (grammar.ebnf `overlay_expr`), the cursor on PLACING. It desugars to the ordinary call
// `overlay(s, r, start[, count])` — PostgreSQL's rewrite. FROM is required. No FILTER / OVER may
// follow (the form is not a function application).
func (p *parser) parseOverlayTail(name string, source exprNode, pos srcPos) (exprNode, error) {
	if err := p.expectKeyword("placing"); err != nil {
		return exprNode{}, err
	}
	replacement, err := p.parseExpr()
	if err != nil {
		return exprNode{}, err
	}
	if err := p.expectKeyword("from"); err != nil {
		return exprNode{}, err
	}
	start, err := p.parseExpr()
	if err != nil {
		return exprNode{}, err
	}
	args := []*exprNode{&source, &replacement, &start}
	if p.peekKeyword() == "for" {
		p.advance()
		count, err := p.parseExpr()
		if err != nil {
			return exprNode{}, err
		}
		args = append(args, &count)
	}
	if err := p.expect(tokRParen); err != nil {
		return exprNode{}, err
	}
	return exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: name, Args: args}, Pos: pos}, nil
}

// peek returns the current token without consuming it.
func (p *parser) peek() token {
	p.note(p.pos)
	return p.tokens[p.pos]
}

// peekKeyword returns the current token if it is a bare word (already folded to lowercase by
// the lexer), else "". A quoted identifier is never a keyword (grammar.md §3).
func (p *parser) peekKeyword() string {
	t := p.peek()
	if t.Kind == tokWord {
		return t.Word
	}
	return ""
}

// peekKeywordAt returns the keyword (a bare, folded word) offset tokens ahead of the cursor if that
// token is a word, else "". Used for the two-token NOT IN/BETWEEN/LIKE lookahead (a
// CLAUDE.md §8 determinism surface — byte-identical across the three parsers).
func (p *parser) peekKeywordAt(offset int) string {
	if p.pos+offset < len(p.tokens) {
		if t := p.tokens[p.pos+offset]; t.Kind == tokWord {
			return t.Word
		}
	}
	return ""
}

// typmodLiteralLookahead reports the token count of a `type(args…) '…'` typed literal, or
// zero if there is none (grammar.md §36). Only parseTypeMod enforces the argument limit,
// once the trailing string distinguishes a typed literal from an ordinary function call.
func (p *parser) typmodLiteralLookahead() int {
	t0 := p.peek()
	if !isIdentKind(t0.Kind) || isReservedWord(t0) {
		return 0
	}
	// An argument is an integer, optionally negated, or a host modifier identifier.
	hasIdentifier := false
	argAt := func(i int) int {
		switch {
		case p.peekKindAt(i) == tokInt:
			return i + 1
		case isIdentKind(p.peekKindAt(i)):
			hasIdentifier = true
			return i + 1
		case p.peekKindAt(i) == tokMinus && p.peekKindAt(i+1) == tokInt:
			return i + 2
		}
		return 0
	}
	if p.peekKindAt(1) != tokLParen {
		return 0
	}
	i := argAt(2)
	if i == 0 {
		return 0
	}
	for p.peekKindAt(i) == tokComma {
		if i = argAt(i + 1); i == 0 {
			return 0
		}
	}
	if p.peekKindAt(i) != tokRParen {
		return 0
	}
	// `TIMESTAMP(p) WITH|WITHOUT TIME ZONE '…'` / `TIME(p) …` (grammar.md §36).
	if kw := p.peekKeyword(); kw == "timestamp" || kw == "time" {
		if w := p.peekKeywordAt(i + 1); (w == "with" || w == "without") &&
			p.peekKeywordAt(i+2) == "time" && p.peekKeywordAt(i+3) == "zone" {
			if hasIdentifier || p.peekKindAt(i+4) != tokStr {
				return 0
			}
			return i + 5
		}
	}
	if p.peekKindAt(i+1) != tokStr {
		return 0
	}
	// Ordinary f(column) calls are common. Only look up a potential host type once the
	// trailing string has distinguished a typed literal from a function call.
	if hasIdentifier && builtinTypeName(t0.Word) {
		return 0
	}
	return i + 2
}

// peekKindAt returns the token kind offset tokens ahead of the cursor, or tokEof past the end.
func (p *parser) peekKindAt(offset int) tokenKind {
	if p.pos+offset < len(p.tokens) {
		return p.tokens[p.pos+offset].Kind
	}
	return tokEof
}

// isWithClauseAtOffset reports whether a WITH clause (`WITH RECURSIVE …`, `WITH <name> ( …`, or
// `WITH <name> AS …`) begins at p.pos+offset (spec/design/cte.md §7), as opposed to an ordinary
// expression or a column named `with`. The shape-based lookahead keeps the recognition unambiguous
// even where `with` is a legal identifier (e.g. `x IN (with)` is a value list, not a nested WITH).
func (p *parser) isWithClauseAtOffset(offset int) bool {
	if p.peekKeywordAt(offset) != "with" {
		return false
	}
	if p.peekKeywordAt(offset+1) == "recursive" {
		return true
	}
	if isIdentKind(p.peekKindAt(offset + 1)) {
		return p.peekKindAt(offset+2) == tokLParen || p.peekKeywordAt(offset+2) == "as"
	}
	return false
}

// isQueryStartAtOffset reports whether a query expression — a SELECT, a VALUES list, a nested WITH
// clause (cte.md §7), or a parenthesized query (grammar.md §25) — begins at p.pos+offset. The §26
// leading-SELECT lookahead, extended with `VALUES (` and WITH, and with a run of `(`s that ends at a
// SELECT / `VALUES (` / WITH where EVERY `(` in the run is closed by a `)` followed by a token that can
// only continue a query — UNION / INTERSECT / EXCEPT / ORDER / LIMIT / OFFSET or a further `)`. Thus `((SELECT 1) UNION SELECT 2)` and
// `((SELECT 1))` are subqueries but `((SELECT 1) + 1)` and `((SELECT 1), 2)` are expressions.
// Precomputed (computeParenQuery), so a long run of `(` can neither exhaust the stack nor cost time
// per probe; a §8 cross-core surface.
func (p *parser) isQueryStartAtOffset(offset int) bool {
	i := p.pos + offset
	return p.isSelectAtIndex(i) || p.isValuesAtIndex(i) || p.isWithClauseAtIndex(i) ||
		(i < len(p.parenQuery) && p.parenQuery[i])
}

// isSelectAtIndex reports whether a SELECT keyword sits at token index i.
func (p *parser) isSelectAtIndex(i int) bool {
	return i < len(p.tokens) && p.tokens[i].Kind == tokWord && p.tokens[i].Word == "select"
}

// isValuesAtIndex reports whether a VALUES list (`VALUES (`) begins at token index i (grammar.md §25)
// — the VALUES keyword followed by a row's `(`, so a column named `values` stays an expression.
func (p *parser) isValuesAtIndex(i int) bool {
	return i+1 < len(p.tokens) && p.tokens[i].Kind == tokWord && p.tokens[i].Word == "values" &&
		p.tokens[i+1].Kind == tokLParen
}

// isWithClauseAtIndex is isWithClauseAtOffset at an absolute token index.
func (p *parser) isWithClauseAtIndex(i int) bool { return p.isWithClauseAtOffset(i - p.pos) }

// isQueryFollowAtIndex reports whether the token at index i may follow a parenthesized query but
// never a parenthesized expression: a set operator, a trailing ORDER/LIMIT/OFFSET/FETCH, or a closing `)`.
func (p *parser) isQueryFollowAtIndex(i int) bool {
	if i >= len(p.tokens) {
		return false
	}
	t := p.tokens[i]
	if t.Kind == tokRParen {
		return true
	}
	if t.Kind != tokWord {
		return false
	}
	switch t.Word {
	case "union", "intersect", "except", "order", "limit", "offset", "fetch":
		return true
	}
	return false
}

// atSubqueryStart reports whether the NEXT token begins a query expression (a SELECT or nested
// WITH) — the disambiguator at every subquery position.
func (p *parser) atSubqueryStart() bool { return p.isQueryStartAtOffset(0) }

// atWithClause reports whether the NEXT token begins a nested WITH clause (cte.md §7).
func (p *parser) atWithClause() bool { return p.isWithClauseAtOffset(0) }

// advance consumes and returns the current token.
func (p *parser) advance() token {
	p.note(p.pos)
	t := p.tokens[p.pos]
	if p.pos+1 < len(p.tokens) {
		p.pos++
	}
	return t
}

// advanceSyntaxWord consumes a keyword of an expression's own syntax. A RENAME COLUMN rewrite of
// stored text skips the token, so a column spelled like it does not rename the syntax.
func (p *parser) advanceSyntaxWord() {
	if p.modifierNames != nil {
		p.modifierNames[p.pos] = true
	}
	p.advance()
}

// expect consumes the current token, requiring its kind to equal want.
func (p *parser) expect(want tokenKind) error {
	if got := p.advance(); got.Kind != want {
		return newError(SyntaxError, "unexpected token")
	}
	return nil
}

// expectKeyword consumes the current token, requiring it to be the given keyword: a bare word
// (already folded by the lexer; kw is lowercase) — never a quoted identifier.
func (p *parser) expectKeyword(kw string) error {
	t := p.advance()
	if t.Kind == tokWord && t.Word == kw {
		return nil
	}
	return newError(SyntaxError, fmt.Sprintf("expected keyword '%s'", kw))
}

// expectTypeName consumes a type name in any type position (column/field definition, ALTER … TYPE,
// CAST, `::`, a typed literal, RETURNING, a JSON_TABLE column, CREATE SEQUENCE … AS): an identifier,
// or PostgreSQL's two-word `character varying` (types.md §15). The two-word form is recognized only
// as two bare words — `character` then `varying` (a quoted word is an ordinary identifier) — and
// returns the alias "character varying", which the catalog resolves to text exactly like varchar.
// Any other `character` stays a one-word name (unknown type → 42704 at resolve). A CLAUDE.md §8
// cross-core determinism surface (spec/design/grammar.md §14).
// Also accepts the bare keyword pair DOUBLE PRECISION as the f64 alias (types.md §2), and
// `TIMESTAMP WITH|WITHOUT TIME ZONE` as the timestamptz / timestamp aliases (four bare words).
func (p *parser) expectTypeName() (string, error) {
	// The character-type keywords (spec/design/bpchar.md §1, grammar.md §6): `char`, `character`,
	// `nchar`, `national char[acter]` — bare words only — then `varying` names varchar; otherwise
	// the blank-padded type, returned as the internal marker charKW so parseTypeModFor can supply
	// the default length 1.
	if n := p.peekCharKeyword(); n > 0 {
		for range n {
			p.advance()
		}
		if p.peekKeyword() == "varying" {
			p.advance() // VARYING
			return "character varying", nil
		}
		return charKW, nil
	}
	if p.peekKeyword() == "double" && p.peekKeywordAt(1) == "precision" {
		p.advance() // DOUBLE
		p.advance() // PRECISION
		return "double precision", nil
	}
	if p.peekKeyword() == "character" && p.peekKeywordAt(1) == "varying" {
		p.advance() // CHARACTER
		p.advance() // VARYING
		return "character varying", nil
	}
	if p.atTimestampTimeZone() {
		base := p.peekKeyword()
		p.advance() // TIMESTAMP | TIME
		with, _ := p.consumeTimeZoneSuffix()
		return datetimeAlias(base, with)
	}
	name, err := p.expectIdentifier()
	if err != nil {
		return "", err
	}
	if err := rejectTimetz(name); err != nil {
		return "", err
	}
	return name, nil
}

// expectIdentifier consumes the current token, requiring it to be an identifier — a bare word
// (folded) or a quoted identifier (exact) — and returns the name (grammar.md §3).
func (p *parser) expectIdentifier() (string, error) {
	t := p.advance()
	if !isIdentKind(t.Kind) {
		return "", newError(SyntaxError, "expected an identifier")
	}
	return t.Word, nil
}

// expectCollationName consumes a quoted collation name after COLLATE (spec/design/collation.md §1).
// The name is a double-quoted identifier — case-sensitive and kept verbatim ("C", "en-US") — so a
// bare word is not accepted (it would case-fold). The lexer rejects a zero-length "" (42601), so a
// quoted name is never empty.
func (p *parser) expectCollationName() (string, error) {
	t := p.advance()
	if t.Kind != tokQuotedIdent {
		return "", newError(SyntaxError, "expected a quoted collation name after COLLATE")
	}
	return t.Word, nil
}

// expectEof requires that all input has been consumed.
func (p *parser) expectEof() error {
	if p.peek().Kind != tokEof {
		return newError(SyntaxError, "unexpected trailing input")
	}
	return nil
}

func toLowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// ParseExpression parses a bare expression — the catalog-load path for a persisted CHECK
// expression (spec/design/constraints.md §4.5). The text was written by renderTokens, so
// it re-lexes to a value-identical token sequence; the caller maps a failure to XX001
// (the file claimed to be well-formed).
func parseExpression(text string) (exprNode, error) {
	tokens, err := lex(text)
	if err != nil {
		return exprNode{}, err
	}
	p := newParser(tokens)
	expr, err := p.parseExpr()
	if err != nil {
		return exprNode{}, err
	}
	if err := p.expectEof(); err != nil {
		return exprNode{}, err
	}
	return expr, nil
}

// parseViewDefinition parses a stored view definition (spec/design/views.md §3): the canonical body
// text as a subquery_expr, with the body's nesting depth (§4.1) — the deepest level its parse
// reached, the body's own subquery_expr level included. Every token position the AST records
// (tableRef NamePos/AliasPos/List*, StarPos) is an index into lex(text), which is what the rename
// rewrites and `*` freezing edit.
func parseViewDefinition(text string) (*queryExpr, int, error) {
	return parseViewDefinitionAt(text, nil)
}

// parseViewDefinitionAt is parseViewDefinition for a body just written by the host, recording
// positions (one per token of lex(text), as createView.BodyPositions holds) on the AST so a
// resolution error points into the statement (spec/design/error-fields.md §10.1). A position list
// that does not line up with the tokens is ignored.
func parseViewDefinitionAt(text string, positions []int32) (*queryExpr, int, error) {
	tokens, err := lex(text)
	if err != nil {
		return nil, 0, err
	}
	if len(positions) != len(tokens) {
		positions = nil
	}
	p := newParserWithPositions(tokens, positions)
	body, err := p.parseSubquery()
	if err != nil {
		return nil, 0, err
	}
	if err := p.expectEof(); err != nil {
		return nil, 0, err
	}
	return &body, p.maxDepth, nil
}

// renderTokens re-renders a token slice as the persisted check-expression text: each token
// rendered by the closed table in spec/fileformat/format.md "Check-expression text", joined
// with single spaces. A byte contract — identical across every core (CLAUDE.md §8).
func renderTokens(tokens []token) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		parts[i] = renderToken(t)
	}
	return strings.Join(parts, " ")
}

// storedRewrite is a stored expression's text being rewritten by an ALTER TABLE.
type storedRewrite struct {
	tokens []token
	// modifierNames marks the identifiers that name no column (parser.modifierNames).
	modifierNames map[int]bool
	// rowFields is each `( table ) . column`, a field selected from the table's whole row (grammar.md
	// §15): the column's token index to the table name's.
	rowFields map[int]int
}

// lexStored lexes and parses the stored expression text of table, whose columns are columns.
func lexStored(text, table string, columns []catColumn) (*storedRewrite, error) {
	tokens, err := lex(text)
	if err != nil {
		return nil, err
	}
	p := newParser(tokens)
	p.modifierNames = map[int]bool{}
	p.fieldBases = map[int]int{}
	if _, err := p.parseExpr(); err != nil {
		return nil, err
	}
	w := &storedRewrite{tokens: tokens, modifierNames: p.modifierNames, rowFields: map[int]int{}}
	if !hasColumn(columns, table) {
		for field, base := range p.fieldBases {
			if tokenNames(tokens[base], table) {
				w.rowFields[field] = base
			}
		}
	}
	return w, nil
}

// render is the rewritten text and its parse. unwrap writes each `( table ) . column` as
// `table . column`, for a table that is getting a column of its own name, which a parenthesized name
// would read.
func (w *storedRewrite) render(unwrap bool) (string, exprNode, error) {
	parens := map[int]bool{}
	if unwrap {
		for field, base := range w.rowFields {
			for depth := 1; depth < field-base-1; depth++ {
				parens[base-depth], parens[base+depth] = true, true
			}
		}
	}
	var out []token
	for i, t := range w.tokens {
		if t.Kind != tokEof && !parens[i] {
			out = append(out, t)
		}
	}
	text := renderTokens(out)
	expr, err := parseExpression(text)
	return text, expr, err
}

// rewriteColumnIdentifier rewrites references to one column of table (whose columns are columns) in
// persisted expression text, leaving function/type/named-argument identifiers and unrelated composite
// fields untouched.
func rewriteColumnIdentifier(text, table, old, next string, columns []catColumn) (string, exprNode, error) {
	// A modifier such as shape(point, -12) looks like a function call. Use
	// the parser's distinction to rewrite only actual column arguments.
	w, err := lexStored(text, table, columns)
	if err != nil {
		return "", exprNode{}, err
	}
	tokens := w.tokens
	for i := range tokens {
		if !tokenNames(tokens[i], old) || w.modifierNames[i] {
			continue
		}
		var prev, prev2, after token
		if i > 0 {
			prev = tokens[i-1]
		}
		if i > 1 {
			prev2 = tokens[i-2]
		}
		if i+1 < len(tokens) {
			after = tokens[i+1]
		}
		_, rowField := w.rowFields[i]
		skip := after.Kind == tokLParen || after.Kind == tokFatArrow || after.Kind == tokStr ||
			prev.Kind == tokDoubleColon || (prev.Kind == tokWord && prev.Word == "as") ||
			(prev.Kind == tokDot && !tokenNames(prev2, table) && !rowField) ||
			(after.Kind == tokDot && old == table)
		if !skip {
			tokens[i] = nameToken(next)
		}
	}
	return w.render(next == table)
}

// rewriteTableQualifier rewrites the qualifier of table old's columns (columns) in persisted
// expression text to next, in `( old ) . column` too.
func rewriteTableQualifier(text, old, next string, columns []catColumn) (string, exprNode, error) {
	w, err := lexStored(text, old, columns)
	if err != nil {
		return "", exprNode{}, err
	}
	tokens := w.tokens
	for _, base := range w.rowFields {
		tokens[base] = nameToken(next)
	}
	for i := 0; i+1 < len(tokens); i++ {
		if tokenNames(tokens[i], old) && tokens[i+1].Kind == tokDot {
			tokens[i] = nameToken(next)
		}
	}
	return w.render(hasColumn(columns, next))
}

// parseNameText parses a name-valued TEXT argument as exactly one identifier — the sequence
// functions' nextval('s') regclass text form (spec/design/grammar.md §3), PostgreSQL's
// SplitIdentifierString rule: surrounding whitespace (space, tab, LF, CR, FF) is ignored; a
// double-quoted name is exact ("" an embedded quote; '""' is the empty name, which never exists);
// otherwise the run of characters up to whitespace or '.' is a bare name, folded to lowercase
// (ASCII). Empty / all-whitespace text, an unterminated quote, anything after the name (internal
// whitespace, trailing characters), or a dotted name is 42602 invalid_name — jed has no schemas and
// does not resolve a qualified name from text. Not length-checked (cost.md §7).
func parseNameText(text string) (string, error) {
	invalid := func() error { return newError(InvalidName, "invalid name syntax") }
	isWS := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
	trimLeft := func(s string) string {
		i := 0
		for i < len(s) && isWS(s[i]) {
			i++
		}
		return s[i:]
	}
	s := trimLeft(text)
	var name, rest string
	if strings.HasPrefix(s, "\"") {
		body := s[1:]
		var sb []byte
		i := 0
		for {
			if i >= len(body) {
				return "", invalid()
			}
			if body[i] == '"' {
				if i+1 < len(body) && body[i+1] == '"' {
					sb = append(sb, '"')
					i += 2
					continue
				}
				rest = body[i+1:]
				break
			}
			sb = append(sb, body[i])
			i++
		}
		name = string(sb)
	} else {
		end := len(s)
		for i := 0; i < len(s); i++ {
			if isWS(s[i]) || s[i] == '.' {
				end = i
				break
			}
		}
		if end == 0 {
			return "", invalid()
		}
		name, rest = asciiLower(s[:end]), s[end:]
	}
	if trimLeft(rest) != "" {
		return "", invalid()
	}
	return name, nil
}

// parenthesizedName is the index of the name in a name's parentheses, `( name )` or `( ( name ) )`,
// whose last `)` is at end.
func parenthesizedName(tokens []token, end int) int {
	for tokens[end].Kind == tokRParen {
		end--
	}
	return end
}

// tokenNames reports whether an identifier token (bare word or quoted) spells exactly name
// (byte-exact after the lexer's fold, grammar.md §3).
func tokenNames(t token, name string) bool {
	return isIdentKind(t.Kind) && t.Word == name
}

// isPlainIdentifier reports whether name survives the lexer written bare: [a-z_][a-z0-9_]*
// (grammar.md §3's quoting rule). Any other name must be rendered double-quoted.
func isPlainIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// nameToken is the token a RENAME rewrite substitutes into persisted expression text: ALWAYS a
// quoted identifier, even for a plain lowercase name — jed has no reserved keywords, so a bare
// `null` / `true` would re-lex as the literal (grammar.md §3, alter.md §2.2). Untouched tokens keep
// their stored spelling.
func nameToken(name string) token { return token{Kind: tokQuotedIdent, Word: name} }

// quoteIdentifier renders name as SQL identifier text by grammar.md §3's quoting rule: bare when
// it matches [a-z_][a-z0-9_]*, else double-quoted with each `"` doubled.
func quoteIdentifier(name string) string {
	if isPlainIdentifier(name) {
		return name
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

// typeNameSQL is a parsed type name (expectTypeName, "[]" appended for an array) and its modifier as
// SQL text that parses back to them: the modifier stands before an array's brackets, and a name the
// parser would read as another is quoted.
func typeNameSQL(name string, tm *typeMod) string {
	base, isArray := strings.CutSuffix(name, "[]")
	switch base {
	case "character varying", "double precision", "timestamp with time zone", "timestamp without time zone",
		"time without time zone":
		// Written as bare words.
	case "char", "character", "nchar":
		// The bare word is the character type, which is parsed as bpchar.
		base = "\"" + base + "\""
	default:
		base = quoteIdentifier(base)
	}
	if tm != nil {
		base += " " + tm.render()
	}
	if isArray {
		base += "[]"
	}
	return base
}

func renderToken(t token) string {
	switch t.Kind {
	case tokWord:
		return t.Word
	case tokInt:
		return strconv.FormatUint(t.Int, 10)
	case tokDecimal:
		// The digit string with '.' inserted `scale` digits from the right. The lexer
		// guarantees scale <= len(coeff) (every fractional digit is in the coefficient), so
		// the insertion point is in range; scale == len renders a leading-dot form (".5")
		// and scale == 0 a trailing-dot form ("1."), both of which re-lex as the same
		// decimal value (spec/fileformat/format.md "Check-expression text").
		split := len(t.Word) - int(t.Int)
		return t.Word[:split] + "." + t.Word[split:]
	case tokStr:
		return "'" + strings.ReplaceAll(t.Word, "'", "''") + "'"
	case tokQuotedIdent:
		// A double-quoted identifier round-trips verbatim with `"` doubled (format v37; a bare word
		// above renders as its folded lowercase spelling).
		return "\"" + strings.ReplaceAll(t.Word, "\"", "\"\"") + "\""
	case tokParam:
		return "$" + strconv.FormatUint(t.Int, 10)
	case tokComma:
		return ","
	case tokDot:
		return "."
	case tokLParen:
		return "("
	case tokRParen:
		return ")"
	case tokLBracket:
		return "["
	case tokRBracket:
		return "]"
	case tokStar:
		return "*"
	case tokPlus:
		return "+"
	case tokMinus:
		return "-"
	case tokSlash:
		return "/"
	case tokPercent:
		return "%"
	case tokEq:
		return "="
	case tokNe:
		return "<>"
	case tokLt:
		return "<"
	case tokGt:
		return ">"
	case tokLe:
		return "<="
	case tokGe:
		return ">="
	case tokFatArrow:
		return "=>"
	case tokColon:
		return ":"
	case tokDoubleColon:
		return "::"
	case tokConcat:
		return "||"
	case tokContains:
		return "@>"
	case tokJsonPathExists:
		return "@?"
	case tokJsonPathMatch:
		return "@@"
	case tokContainedBy:
		return "<@"
	case tokOverlaps:
		return "&&"
	case tokStrictlyLeft:
		return "<<"
	case tokStrictlyRight:
		return ">>"
	case tokNotExtendRight:
		return "&<"
	case tokNotExtendLeft:
		return "&>"
	case tokAdjacent:
		return "-|-"
	case tokArrow:
		return "->"
	case tokArrowText:
		return "->>"
	case tokHashArrow:
		return "#>"
	case tokHashArrowText:
		return "#>>"
	case tokQuestion:
		return "?"
	case tokQuestionPipe:
		return "?|"
	case tokQuestionAmp:
		return "?&"
	case tokHashMinus:
		return "#-"
	case tokTilde:
		return "~"
	case tokTildeStar:
		return "~*"
	case tokBangTilde:
		return "!~"
	case tokBangTildeStar:
		return "!~*"
	case tokOp:
		return t.Word
	default: // TokEof — never inside the parentheses
		return ""
	}
}

// isIdentKind reports whether a token kind can be an identifier: a bare word or a quoted
// identifier (grammar.md §3).
func isIdentKind(k tokenKind) bool { return k == tokWord || k == tokQuotedIdent }

// isReservedWord reports a bare word PostgreSQL reserves (pg_keywords.toml's `reserved` rows), which
// never heads a typed literal (grammar.md §36). A quoted identifier is a name, never the keyword.
func isReservedWord(t token) bool {
	if t.Kind != tokWord {
		return false
	}
	_, found := slices.BinarySearch(pgReservedKeywords, t.Word)
	return found
}

// valuesLabel is the label of a VALUES query's relation (PostgreSQL's "*VALUES*").
const valuesLabel = "*VALUES*"

// valuesQuery builds a VALUES query (grammar.md §25) — a statement, a set-operation operand, or a
// VALUES body with trailing ORDER BY / LIMIT / OFFSET (§42) — as the query `SELECT * FROM (VALUES …)
// ORDER BY … LIMIT … OFFSET …` over an inner VALUES relation labeled *VALUES* (PostgreSQL's name for
// it): the keys resolve against column1, column2, … by name, as "*VALUES*".column1, or by ordinal,
// and an enclosing derived table's alias and column-rename list apply to the query's output unchanged
// (v.column1 in the keys is 42P01, as in PostgreSQL). trailing carries the parsed clauses.
func valuesQuery(rows [][]*exprNode, trailing *selectStmt) queryExpr {
	label := valuesLabel
	inner := tableRef{Name: label, Alias: &label, Values: rows}
	return queryExpr{Select: &selectStmt{
		Items:   selectItems{All: true},
		From:    &inner,
		OrderBy: trailing.OrderBy,
		Limit:   trailing.Limit,
		Offset:  trailing.Offset,
	}}
}

// foldTrailing folds a query expression's trailing ORDER BY / LIMIT / OFFSET (carried on trailing)
// onto its node (grammar.md §25). A parenthesized query is the SAME query as its contents
// (PostgreSQL), so its own trailing clauses are already set: giving one of them a second time —
// `(SELECT … ORDER BY a) ORDER BY b`, `(SELECT … LIMIT 2) LIMIT 1` — is 42601, while a clause the
// contents lack is simply added. A parenthesized nested WITH folds onto its main query.
func foldTrailing(node queryExpr, trailing *selectStmt) error {
	var order *[]orderKey
	var limit, offset **rowCount
	switch {
	case node.Select != nil:
		order, limit, offset = &node.Select.OrderBy, &node.Select.Limit, &node.Select.Offset
	case node.SetOp != nil:
		order, limit, offset = &node.SetOp.OrderBy, &node.SetOp.Limit, &node.SetOp.Offset
	default:
		return foldTrailing(*node.With.Body, trailing)
	}
	if len(trailing.OrderBy) > 0 {
		if len(*order) > 0 {
			return newError(SyntaxError, "multiple ORDER BY clauses not allowed")
		}
		*order = trailing.OrderBy
	}
	if trailing.Offset != nil {
		if *offset != nil {
			return newError(SyntaxError, "multiple OFFSET clauses not allowed")
		}
		*offset = trailing.Offset
	}
	if trailing.Limit != nil {
		if *limit != nil {
			return newError(SyntaxError, "multiple LIMIT clauses not allowed")
		}
		*limit = trailing.Limit
	}
	return nil
}

// rejectSecondWith reports 42601 for a WITH clause whose main query is itself a parenthesized WITH
// query — `WITH a AS (…) (WITH b AS (…) SELECT …)` (PostgreSQL: both clauses would attach to one
// query). A parenthesized WITH query as a set-operation operand is a separate query and is fine.
func rejectSecondWith(body queryExpr) error {
	if body.With != nil {
		return newError(SyntaxError, "multiple WITH clauses not allowed")
	}
	return nil
}
