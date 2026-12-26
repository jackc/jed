package jed

import (
	"fmt"
	"strings"
)

// The operator, aggregate and cast definition statements (builtin-registration.md D12 item 7, step
// D12b; grammar.md §63):
//
//	CREATE OPERATOR symbol ( {FUNCTION | PROCEDURE} = f [, LEFTARG = type] , RIGHTARG = type
//	    [, COMMUTATOR = symbol] [, NEGATOR = symbol] [, RESTRICT = match | matching | opaque] )
//	DROP OPERATOR [IF EXISTS] symbol ( {type | NONE} , type ) [, …] [CASCADE | RESTRICT]
//	CREATE AGGREGATE name ( [argname] type [, …] ) ( SFUNC = f, STYPE = type
//	    [, FINALFUNC = f] [, INITCOND = 'text'] )
//	DROP AGGREGATE [IF EXISTS] name ( [argname] type [, …] ) [, …] [CASCADE | RESTRICT]
//	CREATE CAST ( source AS target ) WITH FUNCTION f [ ( type ) ] [AS ASSIGNMENT | AS IMPLICIT]
//	DROP CAST [IF EXISTS] ( source AS target ) [CASCADE | RESTRICT]
//
// PostgreSQL's attributes jed does not have are 0A000 (JOIN, HASHES and MERGES; COMBINEFUNC,
// MSFUNC, SORTOP, PARALLEL and the other aggregate options; WITHOUT FUNCTION and WITH INOUT), and an
// attribute PostgreSQL does not know either is 42601 (PostgreSQL warns and ignores it). A repeated
// attribute takes its last value, as in PostgreSQL. ALTER OPERATOR and ALTER AGGREGATE are 0A000.

// createOperator is CREATE OPERATOR.
type createOperator struct {
	Name        string
	Function    string
	HasFunction bool
	// Left and Right are the declared operand types (nil: not given).
	Left, Right *funcParamDecl
	Commutator  string
	Negator     string
	Restrict    string
	HasRestrict bool
}

// operRef names an operator by its symbol and operand types (Left nil for NONE).
type operRef struct {
	Name        string
	Left, Right *funcParamDecl
}

// dropOperator is DROP OPERATOR.
type dropOperator struct {
	IfExists bool
	Ops      []operRef
	Cascade  bool
}

// createAggregate is CREATE AGGREGATE.
type createAggregate struct {
	Name string
	Args []funcParamDecl
	// Star is name(*): no arguments, called as count(*) is.
	Star      bool
	SFunc     string
	SType     *funcParamDecl
	FinalFunc string
	InitCond  *string
	// The moving-aggregate implementation (MSFUNC, MINVFUNC, MSTYPE, MFINALFUNC, MINITCOND) and
	// COMBINEFUNC.
	MSFunc, MInvFunc, MFinalFunc string
	MSType                       *funcParamDecl
	MInitCond                    *string
	CombineFunc                  string
	// OrderedSet is an ordered-set aggregate's argument list, name(direct ORDER BY aggregated): Args'
	// first NumDirect entries are its direct arguments. Hypothetical is HYPOTHETICAL, FinalExtra
	// FINALFUNC_EXTRA (the final function also takes the aggregated arguments, as NULLs).
	OrderedSet   bool
	NumDirect    int
	Hypothetical bool
	FinalExtra   bool
	// Kernel is KERNEL = 'name', jed's spelling of an aggregate an engine aggregate kernel computes
	// whole (builtin-registration.md §8 item 12 (a)); nil when absent.
	Kernel *string
}

// dropAggregate is DROP AGGREGATE.
type dropAggregate struct {
	IfExists bool
	Aggs     []funcRef
	Cascade  bool
}

// createCast is CREATE CAST … WITH FUNCTION.
type createCast struct {
	Source, Target funcParamDecl
	Function       string
	// FuncArgs are the function's argument types when written (HasArgs).
	FuncArgs []funcParamDecl
	HasArgs  bool
	Context  CastContext
}

// dropCast is DROP CAST.
type dropCast struct {
	IfExists       bool
	Source, Target funcParamDecl
	Cascade        bool
}

// placedOperatorSpellings maps each placed operator token kind to its spelling (the inverse of
// placedOperatorTokens, `<>` for tokNe, `=>` left out: it is no operator).
var placedOperatorSpellings = func() map[tokenKind]string {
	m := map[tokenKind]string{}
	for sym, k := range placedOperatorTokens {
		if sym == "=>" || sym == "!=" {
			continue
		}
		m[k] = sym
	}
	return m
}()

// operatorSpelling is the symbol an operator token spells (ok=false for any other token).
func operatorSpelling(t token) (string, bool) {
	if t.Kind == tokOp {
		return t.Word, true
	}
	s, ok := placedOperatorSpellings[t.Kind]
	return s, ok
}

// expectOperatorSymbol consumes an operator token and returns its symbol (42601 otherwise).
func (p *parser) expectOperatorSymbol() (string, error) {
	t := p.peek()
	sym, ok := operatorSpelling(t)
	if !ok {
		return "", newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(t)))
	}
	p.advance()
	return sym, nil
}

// parseDefTypeName parses a type in a definition's attribute or argument list: a type name with an
// optional modifier (dropped, as in a signature) and array brackets.
func (p *parser) parseDefTypeName() (funcParamDecl, error) {
	d := funcParamDecl{TypePos: p.here()}
	name, err := p.expectTypeName()
	if err != nil {
		return d, err
	}
	if _, err := p.parseTypeModFor(&name); err != nil {
		return d, err
	}
	if name == "character varying" {
		name = "varchar"
	}
	d.TypeName = name
	d.Array, err = p.consumeArrayBrackets()
	return d, err
}

// defAttribute is one `name [= value]` of a definition's attribute list: the lowercased name and
// whether a value follows (the cursor is then on the value).
func (p *parser) defAttributeName() (string, bool, error) {
	t := p.peek()
	if !isIdentKind(t.Kind) {
		return "", false, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(t)))
	}
	p.advance()
	name := toLowerASCII(t.Word)
	if p.peek().Kind == tokEq {
		p.advance()
		return name, true, nil
	}
	return name, false, nil
}

// expectAttrValue reports 42601 for an attribute written without its value.
func expectAttrValue(name string, has bool) error {
	if !has {
		return newError(SyntaxError, fmt.Sprintf("%s requires a parameter", name))
	}
	return nil
}

// atCreateAggregate reports CREATE [OR REPLACE] AGGREGATE at the cursor.
func (p *parser) atCreateAggregate() bool {
	return p.peekKeywordAt(1) == "aggregate" ||
		(p.peekKeywordAt(1) == "or" && p.peekKeywordAt(2) == "replace" && p.peekKeywordAt(3) == "aggregate")
}

// parseCreateOperator parses CREATE OPERATOR.
func (p *parser) parseCreateOperator() (*createOperator, error) {
	p.advance() // CREATE
	p.advance() // OPERATOR
	if p.peekKeyword() == "class" || p.peekKeyword() == "family" {
		return nil, newError(FeatureNotSupported, "CREATE OPERATOR "+strings.ToUpper(p.peekKeyword())+" is not supported")
	}
	sym, err := p.expectOperatorSymbol()
	if err != nil {
		return nil, err
	}
	co := &createOperator{Name: sym}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	for {
		name, has, err := p.defAttributeName()
		if err != nil {
			return nil, err
		}
		switch name {
		case "function", "procedure":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			if co.Function, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
			co.HasFunction = true
		case "leftarg", "rightarg":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			d, err := p.parseDefTypeName()
			if err != nil {
				return nil, err
			}
			if name == "leftarg" {
				co.Left = &d
			} else {
				co.Right = &d
			}
		case "commutator", "negator":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			s, err := p.expectOperatorSymbol()
			if err != nil {
				return nil, err
			}
			if name == "commutator" {
				co.Commutator = s
			} else {
				co.Negator = s
			}
		case "restrict":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			if co.Restrict, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
			co.HasRestrict = true
		case "join", "hashes", "merges":
			// D12 item 2: they describe an equality operator's join strategies, and comparisons are
			// closed (D8).
			return nil, newError(FeatureNotSupported, "CREATE OPERATOR ... "+strings.ToUpper(name)+" is not supported")
		default:
			return nil, newError(SyntaxError, fmt.Sprintf("operator attribute \"%s\" not recognized", name))
		}
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	return co, p.expectEnd()
}

// expectEnd reports 42601 for input after a statement's end.
func (p *parser) expectEnd() error {
	if p.peek().Kind != tokEof {
		return newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(p.peek())))
	}
	return nil
}

// parseIfExists consumes an optional IF EXISTS.
func (p *parser) parseIfExists() (bool, error) {
	if p.peekKeyword() != "if" {
		return false, nil
	}
	p.advance()
	return true, p.expectKeyword("exists")
}

// parseDropBehavior consumes an optional CASCADE or RESTRICT, reporting CASCADE.
func (p *parser) parseDropBehavior() bool {
	switch p.peekKeyword() {
	case "restrict":
		p.advance()
	case "cascade":
		p.advance()
		return true
	}
	return false
}

// parseDropOperator parses DROP OPERATOR.
func (p *parser) parseDropOperator() (*dropOperator, error) {
	p.advance() // DROP
	p.advance() // OPERATOR
	if p.peekKeyword() == "class" || p.peekKeyword() == "family" {
		return nil, newError(FeatureNotSupported, "DROP OPERATOR "+strings.ToUpper(p.peekKeyword())+" is not supported")
	}
	do := &dropOperator{}
	var err error
	if do.IfExists, err = p.parseIfExists(); err != nil {
		return nil, err
	}
	for {
		sym, err := p.expectOperatorSymbol()
		if err != nil {
			return nil, err
		}
		r := operRef{Name: sym}
		if err := p.expect(tokLParen); err != nil {
			return nil, err
		}
		if p.peekKeyword() == "none" && p.tokens[p.pos+1].Kind == tokComma {
			p.advance()
		} else {
			l, err := p.parseDefTypeName()
			if err != nil {
				return nil, err
			}
			r.Left = &l
		}
		if p.peek().Kind != tokComma {
			return nil, newError(SyntaxError, "missing argument").
				withHint("Use NONE to denote the missing argument of a unary operator.")
		}
		p.advance()
		rt, err := p.parseDefTypeName()
		if err != nil {
			return nil, err
		}
		r.Right = &rt
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		do.Ops = append(do.Ops, r)
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	do.Cascade = p.parseDropBehavior()
	return do, p.expectEnd()
}

// parseAggregateArgs parses an aggregate's argument list after its `(`, up to the `)` (not consumed):
// [args] [ORDER BY args], PostgreSQL's aggr_args. It returns the arguments and, for an ordered-set
// list, how many precede ORDER BY (-1 for a plain list). VARIADIC is 0A000.
func (p *parser) parseAggregateArgs() ([]funcParamDecl, int, error) {
	// ORDER BY at the list's own depth (a type's own parentheses do not count) splits it. Parse the
	// direct part over the tokens before it, ended by a `)`, so a type is never read as a name
	// followed by ORDER.
	orderAt := -1
	for i, depth := p.pos, 0; i+1 < len(p.tokens) && depth >= 0; i++ {
		switch t := p.tokens[i]; {
		case t.Kind == tokLParen:
			depth++
		case t.Kind == tokRParen:
			depth--
		case depth == 0 && t.Kind == tokWord && t.Word == "order" && p.tokens[i+1].Kind == tokWord && p.tokens[i+1].Word == "by":
			orderAt = i
		}
		if orderAt >= 0 {
			break
		}
	}
	list := func() ([]funcParamDecl, error) {
		var out []funcParamDecl
		if p.peek().Kind == tokRParen {
			return nil, nil
		}
		for {
			d, err := p.parseFuncParam(false)
			if err != nil {
				return nil, err
			}
			if d.Variadic {
				return nil, newError(FeatureNotSupported, "a VARIADIC aggregate is not supported")
			}
			out = append(out, d)
			if p.peek().Kind != tokComma {
				return out, nil
			}
			p.advance()
		}
	}
	if orderAt < 0 {
		args, err := list()
		return args, -1, err
	}
	saved := p.tokens
	p.tokens = append(saved[:orderAt:orderAt], token{Kind: tokRParen}, token{Kind: tokEof})
	direct, err := list()
	at := p.pos
	p.tokens = saved
	if err != nil {
		return nil, 0, err
	}
	if at != orderAt {
		return nil, 0, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(saved[at])))
	}
	p.pos = orderAt + 2 // ORDER BY
	aggregated, err := list()
	if err != nil {
		return nil, 0, err
	}
	if len(aggregated) == 0 {
		return nil, 0, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(p.peek())))
	}
	return append(direct, aggregated...), len(direct), nil
}

// parseDefBool parses a Boolean attribute's optional value (PostgreSQL's defGetBoolean): none is
// true; else true/false/on/off or 1/0.
func (p *parser) parseDefBool(name string, has bool) (bool, error) {
	if !has {
		return true, nil
	}
	t := p.peek()
	p.advance()
	switch {
	case t.Kind == tokInt && (t.Word == "1" || t.Word == "0"):
		return t.Word == "1", nil
	case isIdentKind(t.Kind) || t.Kind == tokStr:
		switch toLowerASCII(t.Word) {
		case "true", "on":
			return true, nil
		case "false", "off":
			return false, nil
		}
	}
	return false, newError(SyntaxError, name+" requires a Boolean value")
}

// parseCreateAggregate parses CREATE AGGREGATE. OR REPLACE, the old syntax (BASETYPE) and VARIADIC
// are 0A000.
func (p *parser) parseCreateAggregate() (*createAggregate, error) {
	p.advance() // CREATE
	if p.peekKeyword() == "or" {
		return nil, newError(FeatureNotSupported, "CREATE OR REPLACE AGGREGATE is not supported")
	}
	p.advance() // AGGREGATE
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	ca := &createAggregate{Name: name}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	// The old syntax lists attributes where the arguments go: CREATE AGGREGATE name (BASETYPE = …).
	if isIdentKind(p.peek().Kind) && p.peekKindAt(1) == tokEq {
		return nil, newError(FeatureNotSupported, "the old CREATE AGGREGATE syntax (BASETYPE) is not supported")
	}
	if p.peek().Kind == tokStar {
		p.advance()
		ca.Star = true
	} else {
		args, nd, err := p.parseAggregateArgs()
		if err != nil {
			return nil, err
		}
		ca.Args, ca.OrderedSet, ca.NumDirect = args, nd >= 0, max(nd, 0)
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	for {
		name, has, err := p.defAttributeName()
		if err != nil {
			return nil, err
		}
		switch name {
		case "sfunc", "sfunc1":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			if ca.SFunc, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		case "stype", "stype1":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			d, err := p.parseDefTypeName()
			if err != nil {
				return nil, err
			}
			ca.SType = &d
		case "finalfunc":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			if ca.FinalFunc, err = p.expectIdentifier(); err != nil {
				return nil, err
			}
		case "initcond", "initcond1", "minitcond":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			s, err := p.parseDefTextValue()
			if err != nil {
				return nil, err
			}
			if name == "minitcond" {
				ca.MInitCond = &s
			} else {
				ca.InitCond = &s
			}
		case "msfunc", "minvfunc", "mfinalfunc", "combinefunc":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			fn, err := p.expectIdentifier()
			if err != nil {
				return nil, err
			}
			switch name {
			case "msfunc":
				ca.MSFunc = fn
			case "minvfunc":
				ca.MInvFunc = fn
			case "mfinalfunc":
				ca.MFinalFunc = fn
			default:
				ca.CombineFunc = fn
			}
		case "mstype":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			d, err := p.parseDefTypeName()
			if err != nil {
				return nil, err
			}
			ca.MSType = &d
		case "kernel":
			if err := expectAttrValue(name, has); err != nil {
				return nil, err
			}
			k, err := p.parseDefTextValue()
			if err != nil {
				return nil, err
			}
			ca.Kernel = &k
		case "hypothetical", "finalfunc_extra":
			v, err := p.parseDefBool(name, has)
			if err != nil {
				return nil, err
			}
			if name == "hypothetical" {
				ca.Hypothetical = v
			} else {
				ca.FinalExtra = v
			}
		case "serialfunc", "deserialfunc", "msspace",
			"mfinalfunc_extra", "mfinalfunc_modify", "sortop", "parallel",
			"finalfunc_modify", "sspace", "basetype":
			return nil, newError(FeatureNotSupported, "CREATE AGGREGATE ... "+strings.ToUpper(name)+" is not supported")
		default:
			return nil, newError(SyntaxError, fmt.Sprintf("aggregate attribute \"%s\" not recognized", name))
		}
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	if err := p.expect(tokRParen); err != nil {
		return nil, err
	}
	return ca, p.expectEnd()
}

// parseDefTextValue parses an attribute's literal value as text (PostgreSQL's def_arg): a string, a
// signed number, or a word.
func (p *parser) parseDefTextValue() (string, error) {
	sign := ""
	if p.peek().Kind == tokMinus {
		p.advance()
		sign = "-"
	}
	t := p.peek()
	switch {
	case t.Kind == tokStr && sign == "":
		p.advance()
		return t.Word, nil
	case t.Kind == tokInt || t.Kind == tokDecimal:
		p.advance()
		return sign + renderToken(t), nil
	case isIdentKind(t.Kind) && sign == "":
		p.advance()
		return t.Word, nil
	}
	return "", newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(t)))
}

// parseDropAggregate parses DROP AGGREGATE: each aggregate names its argument types (42601 without).
func (p *parser) parseDropAggregate() (*dropAggregate, error) {
	p.advance() // DROP
	p.advance() // AGGREGATE
	da := &dropAggregate{}
	var err error
	if da.IfExists, err = p.parseIfExists(); err != nil {
		return nil, err
	}
	for {
		name, err := p.expectIdentifier()
		if err != nil {
			return nil, err
		}
		if p.peek().Kind != tokLParen {
			return nil, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(p.peek())))
		}
		if p.peekKindAt(1) == tokStar {
			// name(*): the aggregate of no arguments.
			p.advance()
			p.advance()
			if err := p.expect(tokRParen); err != nil {
				return nil, err
			}
			da.Aggs = append(da.Aggs, funcRef{Name: name, HasArgs: true})
			if p.peek().Kind != tokComma {
				break
			}
			p.advance()
			continue
		}
		// name(args), name(direct ORDER BY aggregated) or name(ORDER BY args): the identity is every
		// argument, in order (PostgreSQL).
		p.advance() // (
		args, _, err := p.parseAggregateArgs()
		if err != nil {
			return nil, err
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		da.Aggs = append(da.Aggs, funcRef{Name: name, HasArgs: true, Args: args})
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	da.Cascade = p.parseDropBehavior()
	return da, p.expectEnd()
}

// parseCastPair parses `( source AS target )`.
func (p *parser) parseCastPair() (funcParamDecl, funcParamDecl, error) {
	if err := p.expect(tokLParen); err != nil {
		return funcParamDecl{}, funcParamDecl{}, err
	}
	src, err := p.parseDefTypeName()
	if err != nil {
		return src, funcParamDecl{}, err
	}
	if err := p.expectKeyword("as"); err != nil {
		return src, funcParamDecl{}, err
	}
	dst, err := p.parseDefTypeName()
	if err != nil {
		return src, dst, err
	}
	return src, dst, p.expect(tokRParen)
}

// parseCreateCast parses CREATE CAST.
func (p *parser) parseCreateCast() (*createCast, error) {
	p.advance() // CREATE
	p.advance() // CAST
	src, dst, err := p.parseCastPair()
	if err != nil {
		return nil, err
	}
	cc := &createCast{Source: src, Target: dst, Context: CastExplicit}
	switch p.peekKeyword() {
	case "without":
		return nil, newError(FeatureNotSupported, "CREATE CAST ... WITHOUT FUNCTION is not supported")
	case "with":
		p.advance()
		if p.peekKeyword() == "inout" {
			return nil, newError(FeatureNotSupported, "CREATE CAST ... WITH INOUT is not supported")
		}
		if err := p.expectKeyword("function"); err != nil {
			return nil, err
		}
	default:
		return nil, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(p.peek())))
	}
	if cc.Function, err = p.expectIdentifier(); err != nil {
		return nil, err
	}
	if p.peek().Kind == tokLParen {
		cc.HasArgs = true
		if cc.FuncArgs, err = p.parseFuncParams(false); err != nil {
			return nil, err
		}
	}
	if p.peekKeyword() == "as" {
		p.advance()
		switch p.peekKeyword() {
		case "assignment":
			cc.Context = CastAssignment
		case "implicit":
			cc.Context = CastImplicit
		default:
			return nil, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", renderToken(p.peek())))
		}
		p.advance()
	}
	return cc, p.expectEnd()
}

// parseDropCast parses DROP CAST.
func (p *parser) parseDropCast() (*dropCast, error) {
	p.advance() // DROP
	p.advance() // CAST
	dc := &dropCast{}
	var err error
	if dc.IfExists, err = p.parseIfExists(); err != nil {
		return nil, err
	}
	if dc.Source, dc.Target, err = p.parseCastPair(); err != nil {
		return nil, err
	}
	dc.Cascade = p.parseDropBehavior()
	return dc, p.expectEnd()
}
