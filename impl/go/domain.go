package jed

// Domains (spec/design/domain.md): erasing a domain-typed declaration to its base type, the per-use
// check plan (§3), and its application at the assignment sites (§4). The DDL that creates, alters,
// and drops domains is in domain_ddl.go. Mirrors impl/rust executor/domain.rs.

import "fmt"

// maxDomainPlanDepth bounds how deeply domain plans may nest while one is built — a domain whose
// check casts to another domain builds that domain's plan inside its own (54001 past it).
const maxDomainPlanDepth = maxCompositeDepth

// erasedDecl is a declared type name with its domain erased (spec/design/domain.md §2).
type erasedDecl struct {
	TypeName  string
	TypeMod   *typeMod
	Domain    domainUse
	Collation string
	HasColl   bool
}

// typeTarget is the type name + modifier naming a resolved type with its typmods — the spelling the
// type resolution of a column, field, or cast reads back to the same type.
func typeTarget(ty dataType, dec *decimalTypmod, vlen *uint32, tm *temporalTypmod) (string, *typeMod) {
	return fieldCastTarget(compositeField{Type: ty, Decimal: dec, VarcharLen: vlen, Temporal: tm})
}

func isBuiltinTypeName(name string) bool {
	if _, ok := builtinTypeNamed(name); ok {
		return true
	}
	_, ok := rangeByName(name)
	return ok
}

// eraseDecl erases a declared type name naming a domain or an array of one (domain.md §2). nil when
// the name is no domain. A modifier on a domain is 42601; d[] of a domain whose base is an array is
// 0A000, and of one whose base carries a modifier takes it as the array's element typmod (array.md
// §13).
func (s *snapshot) eraseDecl(typeName string, tm *typeMod) (*erasedDecl, error) {
	base, element := typeName, false
	if b, ok := cutArraySuffix(typeName); ok {
		base, element = b, true
	}
	if isBuiltinTypeName(base) {
		return nil, nil
	}
	d := s.domains[base]
	if d == nil {
		return nil, nil
	}
	if element {
		if tm != nil {
			return nil, newError(SyntaxError, fmt.Sprintf("type modifier is not allowed for type \"%s\"", d.Name))
		}
		if d.Type.IsArray() {
			return nil, newError(FeatureNotSupported, fmt.Sprintf(
				"an array of domain %s is not supported (its base is an array)", d.Name))
		}
		name, etm := typeTarget(d.Type, d.Decimal, d.VarcharLen, d.Temporal)
		return &erasedDecl{
			TypeName: name + "[]", TypeMod: etm, Domain: domainUse{Name: d.Name, Element: true},
			Collation: d.Collation, HasColl: d.HasColl,
		}, nil
	}
	if tm != nil {
		return nil, newError(SyntaxError, fmt.Sprintf("type modifier is not allowed for type \"%s\"", d.Name))
	}
	name, etm := typeTarget(d.Type, d.Decimal, d.VarcharLen, d.Temporal)
	return &erasedDecl{
		TypeName: name, TypeMod: etm, Domain: domainUse{Name: d.Name},
		Collation: d.Collation, HasColl: d.HasColl,
	}, nil
}

func cutArraySuffix(s string) (string, bool) {
	if len(s) >= 2 && s[len(s)-2:] == "[]" {
		return s[:len(s)-2], true
	}
	return s, false
}

// domainReaches reports whether the domain name is target or has target in its chain of domain bases.
func (s *snapshot) domainReaches(name, target string) bool {
	cur := name
	for i := 0; i <= len(s.domains); i++ {
		if cur == target {
			return true
		}
		d := s.domains[cur]
		if d == nil || d.BaseDomain == nil || d.BaseDomain.Element {
			return false
		}
		cur = d.BaseDomain.Name
	}
	return false
}

// declContainsDomain reports whether the declaration (ty, du) holds the domain target anywhere
// INSIDE a container — an array element use, a composite field (at any depth), or a domain whose
// base does (domain.md §5): the uses an ALTER DOMAIN scan cannot reach.
func (s *snapshot) declContainsDomain(ty dataType, du *domainUse, target string, depth int) bool {
	if depth > maxCompositeDepth {
		return false
	}
	if du != nil {
		if du.Element {
			return s.domainReaches(du.Name, target) || s.domainContains(du.Name, target, depth+1)
		}
		return s.domainContains(du.Name, target, depth+1)
	}
	switch {
	case ty.Comp != nil:
		ct := s.types[ty.Comp.Name]
		if ct == nil {
			return false
		}
		for _, f := range ct.Fields {
			if f.Domain != nil && s.domainReaches(f.Domain.Name, target) {
				return true
			}
			if s.declContainsDomain(f.Type, f.Domain, target, depth+1) {
				return true
			}
		}
		return false
	case ty.Array != nil:
		return s.declContainsDomain(*ty.Array, nil, target, depth+1)
	}
	return false
}

func (s *snapshot) domainContains(name, target string, depth int) bool {
	d := s.domains[name]
	if d == nil {
		return false
	}
	if d.BaseDomain != nil && !d.BaseDomain.Element {
		return s.domainContains(d.BaseDomain.Name, target, depth+1)
	}
	return s.declContainsDomain(d.Type, d.BaseDomain, target, depth+1)
}

// domainPlanKind discriminates a domainPlan.
type domainPlanKind int

const (
	// dpDomain is a Direct use of a domain chain: the base structure's plan first, then NOT NULL
	// (any level), then the checks innermost level first, each level in name order. name is the
	// outermost domain, the one the errors name.
	dpDomain domainPlanKind = iota
	// dpElements checks each element of a non-NULL array.
	dpElements
	// dpFields checks the listed fields of a non-NULL composite, in field order.
	dpFields
)

// domainPlan is a compiled domain check plan (spec/design/domain.md §3).
type domainPlan struct {
	kind    domainPlanKind
	name    string
	notNull bool
	checks  []namedCheck
	base    *domainPlan // dpDomain: the base structure's plan; dpElements: the element plan
	fields  []domainFieldPlan
}

type domainFieldPlan struct {
	index int
	plan  *domainPlan
}

// typeHasComposite reports whether a type has a composite anywhere in it (directly or as an array
// element) — the only non-domain declarations that can hold a domain.
func typeHasComposite(ty dataType) bool {
	switch {
	case ty.Comp != nil:
		return true
	case ty.Array != nil:
		return typeHasComposite(*ty.Array)
	}
	return false
}

// domainValueTable is the one-column relation a domain check resolves against: the checked value,
// named value, of the domain's erased base type (domain.md §1). The label is not a writable name, so
// d.value finds no relation (42P01).
func domainValueTable(d *domainType, defaultCollation string) *catTable {
	coll := ""
	switch {
	case d.HasColl && d.Collation != "C":
		coll = d.Collation
	case !d.HasColl && d.Type.IsCollatable():
		coll = defaultCollation
	}
	return &catTable{Name: "\x00domain", Columns: []catColumn{{
		Name: "value", Type: d.Type, Decimal: d.Decimal, VarcharLen: d.VarcharLen, Temporal: d.Temporal,
		Collation: coll,
	}}}
}

// domainNotNullError is 23502 for a NULL assigned to a NOT NULL domain.
func domainNotNullError(domain string) error {
	return newError(NotNullViolation, "domain "+domain+" does not allow null values").withDataType(domain)
}

// domainCheckError is 23514 for a value failing a domain check.
func domainCheckError(domain, constraint string) error {
	return newError(CheckViolation, fmt.Sprintf("value for domain %s violates check constraint \"%s\"", domain, constraint)).
		withDataType(domain).withConstraint(constraint)
}

// domainPlanCache is the statement-scoped cache of column check plans: keyed by the column's
// declared type and domain use, valid for one catalog generation.
type domainPlanCache struct {
	catGen  uint64
	entries []domainPlanEntry
}

type domainPlanEntry struct {
	ty   dataType
	du   *domainUse
	plan *domainPlan
}

func (c *domainPlanCache) clear() { c.entries = nil }

// compileDomainCheck resolves one domain check expression against its domain's value scope, to be
// applied: every host call must match a dependency recorded with the check, else XX002
// (builtin-registration.md §7 step 7a). Its volatility and cacheability flow into params.
func (db *engine) compileDomainCheck(d *domainType, c *domainCheck, params *paramTypes) (*rExpr, error) {
	node, err := db.resolveDomainCheck(d, c, params, false)
	if err != nil {
		return nil, err
	}
	if call := staleHostCall(node, db.hostRegistry(), c.HostDeps); call != "" {
		return nil, newError(CollationVersionMismatch, "check constraint "+c.Name+" of domain "+d.Name+
			" depends on host function "+call+" whose registered component/version no longer matches the"+
			" file; the constraint must be re-added")
	}
	return node, nil
}

// resolveDomainCheck binds one domain check in its domain's value scope. Only
// validation over every stored value can refresh the recorded type identities.
func (db *engine) resolveDomainCheck(d *domainType, c *domainCheck, params *paramTypes, refresh bool) (*rExpr, error) {
	if c.Unparsed {
		return nil, unparsableError(fmt.Sprintf("check constraint \"%s\" of domain \"%s\"", c.Name, d.Name))
	}
	// Checks that cast to each other's domains compile inside one another; a cycle is bounded here
	// (domain.md §3, cost.md §7b). A plan's walk over a type's structure is bounded by the composite
	// depth gate, so only check compiles count.
	if db.domainPlanDepth >= maxDomainPlanDepth {
		return nil, newError(StatementTooComplex, fmt.Sprintf(
			"domain check plans nest more than %d levels deep", maxDomainPlanDepth))
	}
	table := domainValueTable(d, db.readSnap().defaultCollation)
	s := singleScope(db, table)
	bindings, err := db.hostRegistry().storedBindings(c.HostDeps, refresh)
	if err != nil {
		return nil, err
	}
	s.bindings = bindings
	sub := &paramTypes{}
	db.domainPlanDepth++
	node, _, err := resolve(s, c.Expr, nil, &aggCtx{collecting: false}, sub)
	db.domainPlanDepth--
	if err != nil {
		return nil, err
	}
	params.nonimmutable = params.nonimmutable || sub.nonimmutable
	params.uncacheable = params.uncacheable || sub.uncacheable
	return node, nil
}

// domainPlanFor builds the check plan of a declaration — a type and its domain use (domain.md §3).
// nil when nothing in it is a domain.
func (db *engine) domainPlanFor(ty dataType, du *domainUse, params *paramTypes) (*domainPlan, error) {
	return db.domainPlanInner(ty, du, params)
}

func (db *engine) domainPlanInner(ty dataType, du *domainUse, params *paramTypes) (*domainPlan, error) {
	snap := db.readSnap()
	if du != nil && du.Element {
		p, err := db.domainPlanFor(ty, &domainUse{Name: du.Name}, params)
		if err != nil || p == nil {
			return nil, err
		}
		return &domainPlan{kind: dpElements, base: p}, nil
	}
	if du != nil {
		var chain []*domainType
		cur := du.Name
		for {
			d := snap.domains[cur]
			if d == nil {
				return nil, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", cur))
			}
			chain = append(chain, d)
			if len(chain) > len(snap.domains) {
				return nil, newError(DataCorrupted, "domain "+du.Name+" has a cyclic base")
			}
			if d.BaseDomain == nil || d.BaseDomain.Element {
				break
			}
			cur = d.BaseDomain.Name
		}
		innermost := chain[len(chain)-1]
		base, err := db.domainPlanFor(innermost.Type, innermost.BaseDomain, params)
		if err != nil {
			return nil, err
		}
		plan := &domainPlan{kind: dpDomain, name: chain[0].Name, base: base}
		for _, d := range chain {
			if d.NotNull {
				plan.notNull = true
			}
		}
		for i := len(chain) - 1; i >= 0; i-- {
			d := chain[i]
			for ci := range d.Checks {
				node, err := db.compileDomainCheck(d, &d.Checks[ci], params)
				if err != nil {
					return nil, err
				}
				plan.checks = append(plan.checks, namedCheck{name: d.Checks[ci].Name, node: node})
			}
		}
		return plan, nil
	}
	switch {
	case ty.Comp != nil:
		ct := snap.types[ty.Comp.Name]
		if ct == nil {
			return nil, nil
		}
		var fields []domainFieldPlan
		for i, f := range ct.Fields {
			p, err := db.domainPlanFor(f.Type, f.Domain, params)
			if err != nil {
				return nil, err
			}
			if p != nil {
				fields = append(fields, domainFieldPlan{index: i, plan: p})
			}
		}
		if len(fields) == 0 {
			return nil, nil
		}
		return &domainPlan{kind: dpFields, fields: fields}, nil
	case ty.Array != nil && typeHasComposite(*ty.Array):
		p, err := db.domainPlanFor(*ty.Array, nil, params)
		if err != nil || p == nil {
			return nil, err
		}
		return &domainPlan{kind: dpElements, base: p}, nil
	}
	return nil, nil
}

// declDomainPlan is the check plan of a declaration from the statement-scoped cache (built on first
// use). The fast path — no domain use and no composite in the type — answers without the cache.
func (db *engine) declDomainPlan(ty dataType, du *domainUse) (*domainPlan, error) {
	if du == nil && !typeHasComposite(ty) {
		return nil, nil
	}
	gen := db.readSnap().catGen
	c := &db.domainPlans
	if c.catGen != gen {
		c.entries = nil
		c.catGen = gen
	}
	for _, e := range c.entries {
		if typesEqual(e.ty, ty) && sameDomainUse(e.du, du) {
			return e.plan, nil
		}
	}
	plan, err := db.domainPlanFor(ty, du, &paramTypes{})
	if err != nil {
		return nil, err
	}
	var duCopy *domainUse
	if du != nil {
		cp := *du
		duCopy = &cp
	}
	c.entries = append(c.entries, domainPlanEntry{ty: ty, du: duCopy, plan: plan})
	return plan, nil
}

// columnDomainPlan is the check plan of a table column (its declared type and domain use).
func (db *engine) columnDomainPlan(col *catColumn) (*domainPlan, error) {
	return db.declDomainPlan(col.Type, col.Domain)
}

// columnDomainDefault is the default a column with none of its own takes from its domain (domain.md
// §4): a Direct use's domain default, if any.
func (db *engine) columnDomainDefault(col *catColumn) *defaultExprDef {
	if col.Domain == nil || col.Domain.Element {
		return nil
	}
	if d := db.readSnap().domains[col.Domain.Name]; d != nil {
		return d.Default
	}
	return nil
}

// enforceColumnDomain checks one column's assigned value against its domain plan, if any — the
// assignment sites of domain.md §4.
func (db *engine) enforceColumnDomain(col *catColumn, v Value, rng *stmtRng, meter *costMeter) error {
	plan, err := db.columnDomainPlan(col)
	if err != nil || plan == nil {
		return err
	}
	return db.applyDomainPlan(plan, v, rng, meter)
}

// applyDomainPlan applies a check plan to a value (domain.md §3). Charges only the check
// expressions' own evaluation.
func (db *engine) applyDomainPlan(plan *domainPlan, v Value, rng *stmtRng, m *costMeter) error {
	switch plan.kind {
	case dpDomain:
		if plan.base != nil && !v.IsNull() {
			if err := db.applyDomainPlan(plan.base, v, rng, m); err != nil {
				return err
			}
		}
		if plan.notNull && v.IsNull() {
			return domainNotNullError(plan.name)
		}
		if len(plan.checks) == 0 {
			return nil
		}
		env := &evalEnv{exec: db, rng: rng}
		row := storedRow{v}
		for _, c := range plan.checks {
			r, err := c.node.eval(row, env, m)
			if err != nil {
				return err
			}
			if r.kind == ValBool && !r.boolVal() {
				return domainCheckError(plan.name, c.name)
			}
		}
	case dpElements:
		if v.kind == ValArray {
			for _, e := range v.arrayVal().Elements {
				if err := db.applyDomainPlan(plan.base, e, rng, m); err != nil {
					return err
				}
			}
		}
	case dpFields:
		if v.kind == ValComposite {
			fields := *v.composite()
			for _, f := range plan.fields {
				if f.index < len(fields) {
					if err := db.applyDomainPlan(f.plan, fields[f.index], rng, m); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
