package jed

import (
	"fmt"
	"strconv"
	"strings"
)

// The function-definition statements (builtin-registration.md D12, step D12a; grammar.md §60):
//
//	CREATE [OR REPLACE] FUNCTION name ( [ [argmode] [argname] type [ {DEFAULT | =} expr ] [, …] ] )
//	    RETURNS { type | SETOF type | TABLE ( name type [, …] ) } LANGUAGE internal AS 'kernel'
//	    [IMMUTABLE | STABLE | VOLATILE] [STRICT | CALLED ON NULL INPUT | RETURNS NULL ON NULL INPUT]
//	    [[NOT] LEAKPROOF] [COST n] [ROWS n]
//	DROP FUNCTION [IF EXISTS] name [ ( [ [argmode] [argname] type [, …] ] ) ] [, …] [CASCADE | RESTRICT]
//	ALTER FUNCTION name [ ( … ) ] RENAME TO new_name

// funcParamDecl is one declared parameter of CREATE FUNCTION, or one argument type of a function
// reference.
type funcParamDecl struct {
	Name     string
	TypeName string
	Array    bool
	TypePos  srcPos
	Variadic bool
	Default  *defaultDef
}

// createFunction is CREATE [OR REPLACE] FUNCTION.
type createFunction struct {
	Name        string
	OrReplace   bool
	Params      []funcParamDecl
	Result      string
	ResultArray bool
	ResultPos   srcPos
	// Set is RETURNS SETOF type or RETURNS TABLE (…), whose columns Columns holds (nil otherwise;
	// each a name and a type).
	Set     bool
	Columns []funcParamDecl
	// Window is the WINDOW option: a window function, bound to a window kernel (host_window.go).
	Window bool
	// Kernel is the AS string ("" when absent); HasLanguage whether LANGUAGE internal was given.
	Kernel      string
	HasKernel   bool
	HasLanguage bool
	// The restated facts (nil: omitted, the kernel's).
	Volatility *Volatility
	Strict     *bool
	Leakproof  *bool
	Cost       *int64
	Rows       *int64
}

// funcRef names a function: a name alone, or a name and its argument types.
type funcRef struct {
	Name    string
	HasArgs bool
	Args    []funcParamDecl
}

// dropFunction is DROP FUNCTION.
type dropFunction struct {
	IfExists bool
	Funcs    []funcRef
	Cascade  bool
}

// alterFunction is ALTER FUNCTION … RENAME TO.
type alterFunction struct {
	Func    funcRef
	NewName string
}

// atCreateFunction reports CREATE [OR REPLACE] FUNCTION at the cursor.
func (p *parser) atCreateFunction() bool {
	return p.peekKeywordAt(1) == "function" ||
		(p.peekKeywordAt(1) == "or" && p.peekKeywordAt(2) == "replace" && p.peekKeywordAt(3) == "function")
}

// multiWordTypeStart reports whether the bare word w followed by next begins a multi-word type name
// (double precision, character varying, timestamp with time zone, …): the parameter has no name.
func multiWordTypeStart(w, next string) bool {
	switch w {
	case "double":
		return next == "precision"
	case "character", "char", "nchar", "national":
		return next == "varying" || next == "character" || next == "char"
	case "timestamp", "time":
		return next == "with" || next == "without"
	case "interval":
		switch next {
		case "year", "month", "day", "hour", "minute", "second":
			return true
		}
	}
	return false
}

// parseFuncParam parses `[argmode] [argname] type [{DEFAULT | =} expr]`; withDefault admits the
// default (CREATE FUNCTION). OUT and INOUT are 0A000.
func (p *parser) parseFuncParam(withDefault bool) (funcParamDecl, error) {
	var d funcParamDecl
	afterWord := func() bool {
		k := p.tokens[p.pos+1].Kind
		return isIdentKind(k)
	}
	switch p.peekKeyword() {
	case "in":
		if afterWord() {
			p.advance()
		}
	case "out", "inout":
		if afterWord() {
			return d, newError(FeatureNotSupported, "OUT and INOUT parameters are not supported")
		}
	case "variadic":
		if afterWord() {
			p.advance()
			d.Variadic = true
		}
	}
	// A name precedes the type unless the word is followed by what ends a type.
	if t := p.peek(); isIdentKind(t.Kind) && p.pos+1 < len(p.tokens) {
		next := p.tokens[p.pos+1]
		named := isIdentKind(next.Kind) && !(t.Kind == tokWord && multiWordTypeStart(t.Word, p.peekKeywordAt(1)))
		if next.Kind == tokWord && (next.Word == "default" || next.Word == "array") {
			named = false
		}
		if named {
			d.Name = t.Word
			p.advance()
		}
	}
	d.TypePos = p.here()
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
	if d.Array, err = p.consumeArrayBrackets(); err != nil {
		return d, err
	}
	if withDefault && (p.peekKeyword() == "default" || p.peek().Kind == tokEq) {
		p.advance()
		def, err := p.parseDefaultExprDef()
		if err != nil {
			return d, err
		}
		d.Default = def
	}
	return d, nil
}

// parseFuncParams parses a parenthesized parameter list.
func (p *parser) parseFuncParams(withDefault bool) ([]funcParamDecl, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	var out []funcParamDecl
	if p.peek().Kind == tokRParen {
		p.advance()
		return out, nil
	}
	for {
		d, err := p.parseFuncParam(withDefault)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
		if p.peek().Kind != tokComma {
			break
		}
		p.advance()
	}
	return out, p.expect(tokRParen)
}

// parseCreateFunction parses CREATE [OR REPLACE] FUNCTION. Every LANGUAGE but internal is 42601
// (functions.md §13's tripwire), as is a SQL-standard body; options PostgreSQL has that jed does not
// (SECURITY, SET, PARALLEL, SUPPORT, WINDOW, TRANSFORM) are 0A000; an option given twice or
// contradicting another is 42601.
func (p *parser) parseCreateFunction() (*createFunction, error) {
	p.advance() // CREATE
	cf := &createFunction{}
	if p.peekKeyword() == "or" {
		p.advance()
		p.advance() // REPLACE
		cf.OrReplace = true
	}
	p.advance() // FUNCTION
	name, err := p.expectIdentifier()
	if err != nil {
		return nil, err
	}
	cf.Name = name
	if cf.Params, err = p.parseFuncParams(true); err != nil {
		return nil, err
	}
	redundant := func() error { return newError(SyntaxError, "conflicting or redundant options") }
	unsupported := func(what string) error {
		return newError(FeatureNotSupported, what+" is not supported in CREATE FUNCTION")
	}
	hasReturns := false
	for {
		kw := p.peekKeyword()
		if kw == "" {
			break
		}
		switch kw {
		case "returns":
			if p.peekKeywordAt(1) == "null" {
				// RETURNS NULL ON NULL INPUT
				p.advance()
				p.advance()
				for _, w := range []string{"on", "null", "input"} {
					if err := p.expectKeyword(w); err != nil {
						return nil, err
					}
				}
				if cf.Strict != nil {
					return nil, redundant()
				}
				t := true
				cf.Strict = &t
				continue
			}
			if hasReturns {
				return nil, redundant()
			}
			p.advance()
			hasReturns = true
			switch p.peekKeyword() {
			case "setof":
				p.advance()
				cf.Set = true
			case "table":
				if p.peek().Kind == tokWord && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Kind == tokLParen {
					// RETURNS TABLE ( name type [, …] ): a set of rows of the named columns.
					p.advance()
					cols, err := p.parseFuncParams(false)
					if err != nil {
						return nil, err
					}
					for _, c := range cols {
						if c.Name == "" || c.Variadic {
							return nil, newError(SyntaxError, "a RETURNS TABLE column is a name and a type")
						}
					}
					if len(cols) == 0 {
						return nil, newError(SyntaxError, "RETURNS TABLE needs at least one column")
					}
					cf.Set, cf.Columns = true, cols
					continue
				}
			}
			cf.ResultPos = p.here()
			rn, err := p.expectTypeName()
			if err != nil {
				return nil, err
			}
			if _, err := p.parseTypeModFor(&rn); err != nil {
				return nil, err
			}
			if rn == "character varying" {
				rn = "varchar"
			}
			cf.Result = rn
			if cf.ResultArray, err = p.consumeArrayBrackets(); err != nil {
				return nil, err
			}
		case "language":
			p.advance()
			t := p.advance()
			if !isIdentKind(t.Kind) && t.Kind != tokStr {
				return nil, newError(SyntaxError, "expected a language name")
			}
			if cf.HasLanguage {
				return nil, redundant()
			}
			if toLowerASCII(t.Word) != "internal" {
				return nil, newError(SyntaxError, fmt.Sprintf("language \"%s\" is not supported: only LANGUAGE internal is", t.Word))
			}
			cf.HasLanguage = true
		case "as":
			p.advance()
			s, err := p.expectStringLiteral("a kernel name")
			if err != nil {
				return nil, err
			}
			if cf.HasKernel {
				return nil, redundant()
			}
			if p.peek().Kind == tokComma {
				return nil, newError(InvalidFunctionDefinition, "only one AS item needed for language \"internal\"")
			}
			cf.Kernel, cf.HasKernel = s, true
		case "immutable", "stable", "volatile":
			p.advance()
			if cf.Volatility != nil {
				return nil, redundant()
			}
			v := map[string]Volatility{"immutable": VolatilityImmutable, "stable": VolatilityStable, "volatile": VolatilityVolatile}[kw]
			cf.Volatility = &v
		case "strict":
			p.advance()
			if cf.Strict != nil {
				return nil, redundant()
			}
			t := true
			cf.Strict = &t
		case "called":
			p.advance()
			for _, w := range []string{"on", "null", "input"} {
				if err := p.expectKeyword(w); err != nil {
					return nil, err
				}
			}
			if cf.Strict != nil {
				return nil, redundant()
			}
			f := false
			cf.Strict = &f
		case "leakproof", "not":
			p.advance()
			lp := true
			if kw == "not" {
				if err := p.expectKeyword("leakproof"); err != nil {
					return nil, err
				}
				lp = false
			}
			if cf.Leakproof != nil {
				return nil, redundant()
			}
			cf.Leakproof = &lp
		case "cost":
			p.advance()
			t := p.advance()
			if t.Kind != tokInt {
				return nil, newError(SyntaxError, "COST takes an integer")
			}
			if cf.Cost != nil {
				return nil, redundant()
			}
			c := int64(t.Int)
			cf.Cost = &c
		case "rows":
			// ROWS n: a set-returning function's row estimate, an integer as COST's is.
			p.advance()
			neg := false
			if p.peek().Kind == tokMinus {
				p.advance()
				neg = true
			}
			t := p.advance()
			if t.Kind != tokInt {
				return nil, newError(SyntaxError, "ROWS takes an integer")
			}
			if cf.Rows != nil {
				return nil, redundant()
			}
			r := int64(t.Int)
			if neg {
				r = -r
			}
			cf.Rows = &r
		case "window":
			// WINDOW: a window function (PostgreSQL's prokind 'w').
			p.advance()
			if cf.Window {
				return nil, redundant()
			}
			cf.Window = true
		case "return", "begin":
			// A SQL-standard body is LANGUAGE sql's (functions.md §13).
			return nil, newError(SyntaxError, "a SQL function body is not supported: only LANGUAGE internal is")
		case "security", "external", "set", "parallel", "support", "transform":
			return nil, unsupported(strings.ToUpper(kw))
		default:
			return nil, newError(SyntaxError, fmt.Sprintf("syntax error at or near \"%s\"", kw))
		}
	}
	if p.peek().Kind != tokEof {
		return nil, newError(SyntaxError, "unexpected trailing input")
	}
	if !hasReturns {
		return nil, newError(InvalidFunctionDefinition, "function result type must be specified")
	}
	if !cf.HasLanguage {
		return nil, newError(InvalidFunctionDefinition, "no language specified")
	}
	if !cf.HasKernel {
		return nil, newError(InvalidFunctionDefinition, "no function body specified")
	}
	return cf, nil
}

// parseFuncRef parses `name [ ( [ [argmode] [argname] type [, …] ] ) ]`.
func (p *parser) parseFuncRef() (funcRef, error) {
	name, err := p.expectIdentifier()
	if err != nil {
		return funcRef{}, err
	}
	r := funcRef{Name: name}
	if p.peek().Kind == tokLParen {
		r.HasArgs = true
		if r.Args, err = p.parseFuncParams(false); err != nil {
			return funcRef{}, err
		}
	}
	return r, nil
}

// parseDropFunction parses DROP FUNCTION.
func (p *parser) parseDropFunction() (*dropFunction, error) {
	p.advance() // DROP
	p.advance() // FUNCTION
	df := &dropFunction{}
	if p.peekKeyword() == "if" {
		p.advance()
		if err := p.expectKeyword("exists"); err != nil {
			return nil, err
		}
		df.IfExists = true
	}
	for {
		r, err := p.parseFuncRef()
		if err != nil {
			return nil, err
		}
		df.Funcs = append(df.Funcs, r)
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
		df.Cascade = true
	}
	return df, nil
}

// parseAlterFunction parses ALTER FUNCTION … RENAME TO; SET SCHEMA and every other action are 0A000.
func (p *parser) parseAlterFunction() (*alterFunction, error) {
	p.advance() // ALTER
	p.advance() // FUNCTION
	r, err := p.parseFuncRef()
	if err != nil {
		return nil, err
	}
	af := &alterFunction{Func: r}
	switch p.peekKeyword() {
	case "rename":
		p.advance()
		if err := p.expectKeyword("to"); err != nil {
			return nil, err
		}
		if af.NewName, err = p.expectIdentifier(); err != nil {
			return nil, err
		}
		return af, nil
	case "set":
		if p.peekKeywordAt(1) == "schema" {
			return nil, newError(FeatureNotSupported, "ALTER FUNCTION ... SET SCHEMA is not supported: jed has no schemas")
		}
	}
	return nil, newError(FeatureNotSupported, "ALTER FUNCTION supports only RENAME TO")
}

// funcCostText renders a COST for a message.
func funcCostText(c int64) string { return strconv.FormatInt(c, 10) }
