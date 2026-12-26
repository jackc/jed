package jed

// CREATE DOMAIN, ALTER DOMAIN, DROP DOMAIN (spec/design/domain.md §1, §5, §6). Mirrors impl/rust
// executor/domain_ddl.rs.

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

func domainDone(cost int64) (outcome, error) {
	return outcome{Kind: outcomeStatement, Cost: cost}, nil
}

func duplicateDomainConstraint(c, d string) error {
	return newError(DuplicateObject, fmt.Sprintf("constraint \"%s\" for domain \"%s\" already exists", c, d))
}

func missingDomainConstraint(c, d string) error {
	return newError(UndefinedObject, fmt.Sprintf("constraint \"%s\" of domain \"%s\" does not exist", c, d))
}

// resolvePlainType resolves a declared (non-domain) type name and modifier as a column definition
// does. An unknown name is 42704.
func (db *engine) resolvePlainType(name string, tm *typeMod, pos srcPos) (dataType, typmod, error) {
	missing := func() error {
		return newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", name)).withPosition(int32(pos))
	}
	if base, ok := strings.CutSuffix(name, "[]"); ok {
		var elem dataType
		if t, ok := builtinTypeNamed(base); ok {
			elem = t
		} else {
			ut, ok := db.readSnap().userType(base)
			if !ok {
				return dataType{}, typmod{}, missing()
			}
			elem = ut
		}
		// The declaration's typmod is the element's (array.md §13).
		elem, etm, err := declArrayElem(elem, tm)
		if err != nil {
			return dataType{}, typmod{}, err
		}
		return arrayT(elem), etm, nil
	}
	if r, ok := rangeByName(name); ok {
		if tm != nil {
			return dataType{}, typmod{}, newError(FeatureNotSupported, "a type modifier on a range type is not supported")
		}
		return rangeT(rangeElemOf(r).dataType()), typmod{}, nil
	}
	if _, ok := builtinTypeNamed(name); ok {
		return resolveBuiltinDecl(name, tm)
	}
	ut, ok := db.readSnap().userType(name)
	if !ok {
		return dataType{}, typmod{}, missing()
	}
	if tm != nil && ut.Host != nil && ut.Host.entry != nil && ut.Host.entry.hasTypmod() {
		// A host type that registers a typmod takes it as a domain base (host-types.md §2.5).
		ht, _, err := hostDeclType(ut, tm)
		return ht, typmod{}, err
	}
	if tm != nil {
		return dataType{}, typmod{}, newError(SyntaxError, fmt.Sprintf("type modifier is not allowed for type \"%s\"", name))
	}
	return ut, typmod{}, nil
}

// validateDomainCheck validates one domain CHECK (domain.md §1) against the domain being defined and
// returns its host-function dependencies: a table CHECK's rule (extensibility.md §7.1.2,
// builtin-registration.md §7 step 7a) — each host function declares a component identity (42P17),
// with no volatility gate.
func (db *engine) validateDomainCheck(d *domainType, def *checkDef) ([]hostFuncDep, error) {
	if err := rejectCheckStructure(def.Expr, db.hostRegistry()); err != nil {
		return nil, err
	}
	table := domainValueTable(d, db.readSnap().defaultCollation)
	node, ty, err := resolve(singleScope(db, table), def.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil {
		return nil, err
	}
	if ty.kind != rtBool && ty.kind != rtNull {
		return nil, positionError(typeError("argument of CHECK must be type boolean, not type "+rtName(ty)), exprLocation(def.Expr))
	}
	return collectCheckHostDeps(node, db.hostRegistry())
}

// domainDefaultOf is the DEFAULT of a domain (domain.md §1). A host function in it takes a column
// DEFAULT's rule (extensibility.md §7.1.1): admitted, nothing recorded, resolved only by a write that
// applies it.
func (db *engine) domainDefaultOf(d *domainType, def *defaultDef) (*defaultExprDef, error) {
	return db.buildDomainDefault(d.Type, d.Name, def)
}

// executeCreateDomain runs CREATE DOMAIN (spec/design/domain.md §1).
func (db *engine) executeCreateDomain(cd *createDomain) (outcome, error) {
	if err := checkReservedName("type", cd.Name); err != nil {
		return outcome{}, err
	}
	snap := db.readSnap()
	if snap.typeNameTaken(cd.Name) {
		return outcome{}, newError(DuplicateObject, fmt.Sprintf("type \"%s\" already exists", cd.Name))
	}
	erased, err := snap.eraseDecl(cd.TypeName, cd.TypeMod)
	if err != nil {
		return outcome{}, err
	}
	name, tm := cd.TypeName, cd.TypeMod
	if erased != nil {
		name, tm = erased.TypeName, erased.TypeMod
	}
	ty, typ, err := db.resolvePlainType(name, tm, cd.TypePos)
	if err != nil {
		return outcome{}, err
	}
	d := &domainType{Name: cd.Name, Type: ty, Decimal: typ.Decimal, VarcharLen: typ.VarcharLen, Temporal: typ.Temporal}
	if erased != nil {
		du := erased.Domain
		d.BaseDomain = &du
		d.Collation, d.HasColl = erased.Collation, erased.HasColl
		if !du.Element {
			if b := snap.domains[du.Name]; b != nil {
				d.Default = b.Default
			}
		}
	}
	if cd.HasColl {
		if !d.Type.IsCollatable() {
			return outcome{}, typeError("collations are not supported by type " + d.Type.CanonicalName())
		}
		if _, err := resolveCollationName(db, cd.Collation); err != nil {
			return outcome{}, err
		}
		d.Collation, d.HasColl = cd.Collation, true
	}
	if cd.Default != nil {
		if d.Default, err = db.domainDefaultOf(d, cd.Default); err != nil {
			return outcome{}, err
		}
	}
	checkDeps := make([][]hostFuncDep, len(cd.Checks))
	for i := range cd.Checks {
		if checkDeps[i], err = db.validateDomainCheck(d, &cd.Checks[i]); err != nil {
			return outcome{}, err
		}
	}
	// Naming (domain.md §1): the NOT NULL first, then the checks in declaration order.
	var explicit []string
	for _, c := range cd.Checks {
		if c.Name != "" {
			explicit = append(explicit, c.Name)
		}
	}
	if cd.NotNull {
		d.NotNull = true
		d.NotNullName = cd.NotNullName
		if d.NotNullName == "" {
			d.NotNullName = chooseObjectName(cd.Name, "", false, "not_null", func(n string) bool {
				return slices.Contains(explicit, n)
			})
		}
	}
	for i, c := range cd.Checks {
		cname := c.Name
		if cname != "" {
			if d.hasConstraint(cname) {
				return outcome{}, duplicateDomainConstraint(cname, cd.Name)
			}
		} else {
			cname = chooseObjectName(cd.Name, "", false, "check", func(n string) bool {
				return d.hasConstraint(n) || slices.Contains(explicit, n)
			})
		}
		d.Checks = append(d.Checks, domainCheck{Name: cname, ExprText: c.Text, Expr: c.Expr, HostDeps: checkDeps[i]})
	}
	sortDomainChecks(d)
	db.working().putDomain(d)
	return domainDone(0)
}

func sortDomainChecks(d *domainType) {
	sort.SliceStable(d.Checks, func(i, j int) bool { return d.Checks[i].Name < d.Checks[j].Name })
}

// domainForAlter is the domain name for ALTER DOMAIN / DROP DOMAIN: 42704 when no type has the
// name, 42809 when a composite or enum does.
func (db *engine) domainForAlter(name string) (*domainType, error) {
	snap := db.readSnap()
	if d := snap.domains[name]; d != nil {
		return d.cloneDomain(), nil
	}
	if snap.typeNameTaken(name) {
		return nil, newError(WrongObjectType, name+" is not a domain")
	}
	return nil, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", name))
}

type domainScanTable struct {
	scope string
	table *catTable
}

// domainScanTables are the tables (main, then session-temporary) an ALTER DOMAIN scans.
func (db *engine) domainScanTables() []domainScanTable {
	var out []domainScanTable
	for _, t := range db.readSnap().tablesSorted() {
		out = append(out, domainScanTable{"main", t})
	}
	if tmp := db.tempSnap(); tmp != nil {
		for _, t := range tmp.tablesSorted() {
			out = append(out, domainScanTable{"temp", t})
		}
	}
	return out
}

// refuseDomainContainers is 0A000 when a table column holds the domain inside an array or a
// composite — the values an ALTER DOMAIN scan cannot reach (domain.md §5).
func (db *engine) refuseDomainContainers(name string) error {
	snap := db.readSnap()
	for _, st := range db.domainScanTables() {
		for i := range st.table.Columns {
			c := &st.table.Columns[i]
			if snap.declContainsDomain(c.Type, c.Domain, name, 0) {
				return newError(FeatureNotSupported, fmt.Sprintf(
					"cannot alter type \"%s\" because column \"%s.%s\" uses it", name, st.table.Name, c.Name))
			}
		}
	}
	return nil
}

// scanDomainValues scans every stored value of the domain name (a column whose Direct use reaches
// it), in table, column, and row order, calling bad on each; the first true is the error fail
// builds from the table and column names (domain.md §5).
func (db *engine) scanDomainValues(name string, meter *costMeter, bad func(Value, *costMeter) (bool, error), fail func(t, col string) error) error {
	snap := db.readSnap()
	for _, st := range db.domainScanTables() {
		t := st.table
		var cols []int
		for i := range t.Columns {
			u := t.Columns[i].Domain
			if u != nil && !u.Element && snap.domainReaches(u.Name, name) {
				cols = append(cols, i)
			}
		}
		if len(cols) == 0 {
			continue
		}
		scope := st.scope
		store := db.lkpStoreScoped(&scope, t.Name)
		mask := make([]bool, len(t.Columns))
		for _, i := range cols {
			mask[i] = true
		}
		rows, pages, slabs, err := store.ScanWithUnits(mask)
		if err != nil {
			return err
		}
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		for _, i := range cols {
			for _, e := range rows {
				if err := meter.Step(); err != nil {
					return err
				}
				meter.Charge(costs.StorageRowRead)
				row, err := store.resolveInlineColumns(e.Row)
				if err != nil {
					return err
				}
				isBad, err := bad(row[i], meter)
				if err != nil {
					return err
				}
				if isBad {
					return fail(t.Name, t.Columns[i].Name)
				}
			}
		}
	}
	return nil
}

// validateDomainCheckRows validates the domain's check c over every stored value (23514 on FALSE).
// Every value is checked under the current registry, so c's host-function dependencies are recorded
// anew from this resolution rather than verified (extensibility.md §7.1.2's re-collection; ADD
// CONSTRAINT and VALIDATE CONSTRAINT, builtin-registration.md §7 step 7a).
func (db *engine) validateDomainCheckRows(d *domainType, c *domainCheck, meter *costMeter) error {
	if err := db.refuseDomainContainers(d.Name); err != nil {
		return err
	}
	rx, err := db.resolveDomainCheck(d, c, &paramTypes{}, true)
	if err != nil {
		return err
	}
	if c.HostDeps, err = collectCheckHostDeps(rx, db.hostRegistry()); err != nil {
		return err
	}
	env := &evalEnv{exec: db, rng: db.session.statementRng()}
	return db.scanDomainValues(d.Name, meter, func(v Value, m *costMeter) (bool, error) {
		r, err := rx.eval(storedRow{v}, env, m)
		if err != nil {
			return false, err
		}
		return r.kind == ValBool && !r.boolVal(), nil
	}, func(t, col string) error {
		return newError(CheckViolation, fmt.Sprintf(
			"column \"%s\" of table \"%s\" contains values that violate the new constraint", col, t)).withTable(t).withColumn(col)
	})
}

// executeAlterDomain runs ALTER DOMAIN (spec/design/domain.md §5).
func (db *engine) executeAlterDomain(ad *alterDomain) (outcome, error) {
	d, err := db.domainForAlter(ad.Name)
	if err != nil {
		return outcome{}, err
	}
	meter := db.session.newMeter()
	switch ad.Kind {
	case adSetDefault:
		if d.Default, err = db.domainDefaultOf(d, ad.Default); err != nil {
			return outcome{}, err
		}
	case adDropDefault:
		if d.Default == nil {
			return domainDone(0)
		}
		d.Default = nil
	case adDropNotNull:
		if !d.NotNull {
			return domainDone(0)
		}
		d.NotNull, d.NotNullName = false, ""
	case adSetNotNull, adAddNotNull:
		if ad.Kind == adAddNotNull && ad.NotValid {
			return outcome{}, newError(FeatureNotSupported, "NOT NULL constraints cannot be marked NOT VALID")
		}
		if d.NotNull {
			return domainDone(0)
		}
		name := ""
		if ad.Kind == adAddNotNull {
			name = ad.ConName
		}
		if name != "" && d.hasConstraint(name) {
			return outcome{}, duplicateDomainConstraint(name, d.Name)
		}
		if err := db.refuseDomainContainers(d.Name); err != nil {
			return outcome{}, err
		}
		if err := db.scanDomainValues(d.Name, meter, func(v Value, _ *costMeter) (bool, error) {
			return v.IsNull(), nil
		}, func(t, col string) error {
			return newError(NotNullViolation, fmt.Sprintf("column \"%s\" of table \"%s\" contains null values", col, t)).
				withTable(t).withColumn(col)
		}); err != nil {
			return outcome{}, err
		}
		if name == "" {
			name = chooseObjectName(d.Name, "", false, "not_null", d.hasConstraint)
		}
		d.NotNull, d.NotNullName = true, name
	case adAddCheck:
		deps, err := db.validateDomainCheck(d, &ad.Check)
		if err != nil {
			return outcome{}, err
		}
		name := ad.Check.Name
		if name != "" {
			if d.hasConstraint(name) {
				return outcome{}, duplicateDomainConstraint(name, d.Name)
			}
		} else {
			name = chooseObjectName(d.Name, "", false, "check", d.hasConstraint)
		}
		c := domainCheck{Name: name, ExprText: ad.Check.Text, Expr: ad.Check.Expr, NotValid: ad.NotValid, HostDeps: deps}
		if !ad.NotValid {
			if err := db.validateDomainCheckRows(d, &c, meter); err != nil {
				return outcome{}, err
			}
		}
		d.Checks = append(d.Checks, c)
		sortDomainChecks(d)
	case adDropConstraint:
		i := slices.IndexFunc(d.Checks, func(c domainCheck) bool { return c.Name == ad.ConName })
		switch {
		case d.NotNull && d.NotNullName == ad.ConName:
			d.NotNull, d.NotNullName = false, ""
		case i >= 0:
			d.Checks = slices.Delete(d.Checks, i, i+1)
		case ad.IfExists:
			return domainDone(0)
		default:
			return outcome{}, missingDomainConstraint(ad.ConName, d.Name)
		}
	case adValidateConstraint:
		i := slices.IndexFunc(d.Checks, func(c domainCheck) bool { return c.Name == ad.ConName })
		if i < 0 {
			if d.NotNull && d.NotNullName == ad.ConName {
				return outcome{}, newError(WrongObjectType, fmt.Sprintf(
					"constraint \"%s\" of domain \"%s\" is not a check constraint", ad.ConName, d.Name))
			}
			return outcome{}, missingDomainConstraint(ad.ConName, d.Name)
		}
		if !d.Checks[i].NotValid {
			return domainDone(0)
		}
		c := d.Checks[i]
		if err := db.validateDomainCheckRows(d, &c, meter); err != nil {
			return outcome{}, err
		}
		d.Checks[i].NotValid = false
		d.Checks[i].HostDeps = c.HostDeps
	case adRenameConstraint:
		if !d.hasConstraint(ad.ConName) {
			return outcome{}, missingDomainConstraint(ad.ConName, d.Name)
		}
		if ad.ConName != ad.NewName && d.hasConstraint(ad.NewName) {
			return outcome{}, duplicateDomainConstraint(ad.NewName, d.Name)
		}
		if d.NotNull && d.NotNullName == ad.ConName {
			d.NotNullName = ad.NewName
		} else {
			for i := range d.Checks {
				if d.Checks[i].Name == ad.ConName {
					d.Checks[i].Name = ad.NewName
				}
			}
		}
		sortDomainChecks(d)
	case adRenameTo:
		return db.renameDomain(d, ad.NewName)
	}
	db.working().putDomain(d)
	return domainDone(meter.Accrued)
}

func renameDomainBlocked(name, why string) error {
	return newError(FeatureNotSupported, fmt.Sprintf(
		"cannot rename domain %s: %s", name, why))
}

// renameDomain is ALTER DOMAIN d RENAME TO new (domain.md §5): every by-name reference follows;
// 0A000 while a view or a stored expression names the domain.
func (db *engine) renameDomain(d *domainType, newName string) (outcome, error) {
	if err := checkReservedName("type", newName); err != nil {
		return outcome{}, err
	}
	if db.readSnap().typeNameTaken(newName) {
		return outcome{}, newError(DuplicateObject, fmt.Sprintf("type \"%s\" already exists", newName))
	}
	old := d.Name
	if len(db.viewsDependingOnSet([]viewObject{{kind: viewDepType, name: old}})) > 0 {
		return outcome{}, renameDomainBlocked(old, "a view depends on it")
	}
	if what, ok := db.storedExprTypeDependent(old, nil); ok {
		return outcome{}, renameDomainBlocked(old, what+" names it in its stored expression text")
	}
	if defs := db.readSnap().functionsNamingType(old); len(defs) > 0 {
		return outcome{}, renameDomainBlocked(old, "function "+defs[0].display()+" names it in its signature")
	}
	renameUse := func(u *domainUse) *domainUse {
		if u != nil && u.Name == old {
			cp := *u
			cp.Name = newName
			return &cp
		}
		return u
	}
	for _, o := range db.readSnap().domainsSorted() {
		if o.Name != old && o.BaseDomain != nil && o.BaseDomain.Name == old {
			c := o.cloneDomain()
			c.BaseDomain = renameUse(c.BaseDomain)
			db.working().putDomain(c)
		}
	}
	for _, ct := range db.readSnap().compositeTypesSorted() {
		if !slices.ContainsFunc(ct.Fields, func(f compositeField) bool { return f.Domain != nil && f.Domain.Name == old }) {
			continue
		}
		c := &compositeType{Name: ct.Name, Fields: append([]compositeField(nil), ct.Fields...)}
		for i := range c.Fields {
			c.Fields[i].Domain = renameUse(c.Fields[i].Domain)
		}
		db.working().putType(c)
	}
	for _, temp := range []bool{false, true} {
		var snap *snapshot
		if temp {
			snap = db.tempSnap()
		} else {
			snap = db.readSnap()
		}
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			if !slices.ContainsFunc(t.Columns, func(c catColumn) bool { return c.Domain != nil && c.Domain.Name == old }) {
				continue
			}
			nt := *t
			nt.Columns = append([]catColumn(nil), t.Columns...)
			for i := range nt.Columns {
				nt.Columns[i].Domain = renameUse(nt.Columns[i].Domain)
			}
			if temp {
				db.tempWorking().replaceTableDef(&nt)
			} else {
				db.working().replaceTableDef(&nt)
			}
		}
	}
	db.working().removeDomain(old)
	d.Name = newName
	db.working().putDomain(d)
	return domainDone(0)
}

// textNamesIdentifier reports whether stored expression text contains an identifier token spelled
// name — a bare word or a quoted identifier. Text that does not lex names nothing.
func textNamesIdentifier(text, name string) bool {
	toks, err := lex(text)
	if err != nil {
		return false
	}
	for _, t := range toks {
		if (t.Kind == tokWord || t.Kind == tokQuotedIdent) && t.Word == name {
			return true
		}
	}
	return false
}

// storedExprTypeDependent is the first stored expression that names the user-defined type name as a
// type — a cast target or a typed literal (exprNamesType) — described as PostgreSQL's 2BP01 detail
// names the dependent (composite.md §7). Scanned in a fixed order (CLAUDE.md §8): the main then the
// session-temporary tables in name byte order, each table's columns in ordinal order (DEFAULT, then
// generation expression), its CHECKs in stored order, its indexes' key expressions and predicates in
// index-name order; then the domains in name order (default, then checks), skipping the domains in
// dropping. Stored text this binary cannot parse falls back to the conservative identifier-token
// scan.
func (db *engine) storedExprTypeDependent(name string, dropping []string) (string, bool) {
	names := func(text string, expr *exprNode, unparsed bool) bool {
		if unparsed {
			return textNamesIdentifier(text, name)
		}
		return exprNamesType(expr, name)
	}
	for _, snap := range []*snapshot{db.readSnap(), db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			for _, c := range t.Columns {
				if de := c.DefaultExpr; de != nil && names(de.ExprText, &de.Expr, de.Unparsed) {
					return "default value for column " + c.Name + " of table " + t.Name, true
				}
				if de := c.Generated; de != nil && names(de.ExprText, &de.Expr, de.Unparsed) {
					return "column " + c.Name + " of table " + t.Name, true
				}
			}
			for i := range t.Checks {
				ck := &t.Checks[i]
				if names(ck.ExprText, &ck.Expr, ck.Unparsed) {
					return "constraint " + ck.Name + " on table " + t.Name, true
				}
			}
			indexes := slices.Clone(t.Indexes)
			slices.SortFunc(indexes, func(a, b indexDef) int { return strings.Compare(a.Name, b.Name) })
			for _, ix := range indexes {
				hit := false
				for _, k := range ix.Keys {
					if k.Expr != nil && names(k.Expr.ExprText, &k.Expr.Expr, k.Expr.Unparsed) {
						hit = true
					}
				}
				if p := ix.Predicate; p != nil && names(p.ExprText, &p.Expr, p.Unparsed) {
					hit = true
				}
				if hit {
					return "index " + ix.Name, true
				}
			}
		}
	}
	for _, d := range db.readSnap().domainsSorted() {
		if slices.Contains(dropping, d.Name) {
			continue
		}
		if de := d.Default; de != nil && names(de.ExprText, &de.Expr, de.Unparsed) {
			return "type " + d.Name, true
		}
		for i := range d.Checks {
			ck := &d.Checks[i]
			if names(ck.ExprText, &ck.Expr, ck.Unparsed) {
				return "constraint " + ck.Name, true
			}
		}
	}
	return "", false
}

// domainDependent is the first dependent blocking a drop of the domain name (domain.md §6),
// ignoring any domain in dropping.
func (db *engine) domainDependent(name string, dropping []string) (string, bool) {
	for _, snap := range []*snapshot{db.readSnap(), db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			for _, c := range t.Columns {
				if c.Domain != nil && c.Domain.Name == name {
					return "column " + c.Name + " of table " + t.Name, true
				}
			}
		}
	}
	for _, ct := range db.readSnap().compositeTypesSorted() {
		for _, f := range ct.Fields {
			if f.Domain != nil && f.Domain.Name == name {
				return "field " + f.Name + " of type " + ct.Name, true
			}
		}
	}
	for _, o := range db.readSnap().domainsSorted() {
		if !slices.Contains(dropping, o.Name) && o.BaseDomain != nil && o.BaseDomain.Name == name {
			return "type " + o.Name, true
		}
	}
	return "", false
}

// executeDropDomain runs DROP DOMAIN (spec/design/domain.md §6); DROP TYPE of a domain comes here too.
func (db *engine) executeDropDomain(dd *dropDomain) (outcome, error) {
	var names []string
	for _, n := range dd.Names {
		snap := db.readSnap()
		if snap.domains[n] == nil {
			if snap.typeNameTaken(n) {
				return outcome{}, newError(WrongObjectType, fmt.Sprintf("\"%s\" is not a domain", n))
			}
			if dd.IfExists {
				continue
			}
			return outcome{}, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", n))
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if dep, ok := db.domainDependent(n, names); ok {
			if dd.Cascade {
				return outcome{}, newError(FeatureNotSupported,
					"DROP DOMAIN ... CASCADE of a domain a column, field, or domain uses is not supported: "+dep)
			}
			return outcome{}, newError(DependentObjectsStillExist,
				"cannot drop type "+n+" because other objects depend on it: "+dep).withDetail(db.dropTypeDetail(n, names))
		}
	}
	// A stored expression that names a domain in a cast or typed literal depends on it
	// (composite.md §7). CASCADE would drop the default, constraint, index, or column: 0A000.
	for _, n := range names {
		if dep, ok := db.storedExprTypeDependent(n, names); ok {
			if dd.Cascade {
				return outcome{}, newError(FeatureNotSupported,
					"DROP DOMAIN ... CASCADE of a domain a stored expression uses is not supported: "+dep)
			}
			return outcome{}, newError(DependentObjectsStillExist,
				"cannot drop type "+n+" because other objects depend on it: "+dep).withDetail(db.dropTypeDetail(n, names))
		}
	}
	// A function definition naming a domain depends on it (builtin-registration.md D12 item 3).
	for _, n := range names {
		if err := db.dropTypeFunctions(n, dd.Cascade); err != nil {
			return outcome{}, err
		}
	}
	deps := make([]viewObject, len(names))
	for i, n := range names {
		deps[i] = viewObject{kind: viewDepType, name: n}
	}
	views, err := db.dropDependentViews(deps, dd.Cascade, func(d viewDep) string { return "type " + d.Name })
	if err != nil {
		return outcome{}, withDependentsDetail(err, func() string {
			// The first domain a view reads is the one the message names (name byte order).
			if users := db.viewsDependingOnSet(deps); len(users) > 0 {
				return db.dropTypeDetail(users[0].dep.Name, names)
			}
			return ""
		})
	}
	for _, v := range views {
		db.removeViewScoped(v)
	}
	for _, n := range names {
		db.working().removeDomain(n)
	}
	return domainDone(0)
}
