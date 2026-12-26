package jed

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Set-returning functions in FROM — planning and row production. This file holds the resolvers that
// turn a table-position function call into a synthetic table + srfPlan (resolveSRF and the per-family
// resolvers: generate_series, unnest, the JSON each/record/populate functions, JSON_TABLE, and the
// jed_* catalog relations), and the matching row producers (generateSeriesRows/unnestRows/jsonSrfRows/
// jsonTableRows and the jed{Tables,Columns,Indexes,Constraints}Rows introspection sources), plus the
// JSON_TABLE column-tree machinery.

// resolveSRF resolves a table function into a synthetic relation and its generator (functions.md
// §10). Its arguments see earlier FROM items through the implicit lateral parent. A single
// output column's name follows PostgreSQL's
// single-column function-alias rule (srfColumnName): a named OUT parameter, else the table alias
// when one is given (generate_series(1,5) AS g ⇒ column g), else the function name.
func (db *engine) resolveSRF(name string, namePos srcPos, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	// A host argument converts by a retry once the resolution as written declines it, into the
	// family of the function's [[set_returning]] rows (host-types.md §5.2 "A resolver-routed
	// function's argument"). The probe scope is the arguments' own, fresh per call.
	// A set-returning host function or definition (host_srf.go): its own name, or, once the built-in
	// resolver declines a call with 42883, a built-in set-returning name it overloads.
	reg := db.hostRegistry()
	hostSet := func() (*catTable, *srfPlan, error) {
		argScope := &scope{rels: nil, parent: parent, catalog: db, allowSubquery: true, ctes: ctes, hints: scopeHints{lateralActive: true}}
		return db.resolveHostSRF(name, args, argNames, alias, columnDefs, argScope, ptypes)
	}
	if reg.hasSetFunction(name) && !reg.reservedTier().isSetReturningName(name) {
		return hostSet()
	}
	// A built-in set-returning name no resolver hook types registers its rows as set-returning
	// functions naming their set kernels (builtin-registration.md §7 step 6c item 4): its calls are
	// matched with the host set-returning functions of the name, as a scalar call is.
	if t := reg.reservedTier(); (t.setHook(name) == hookNone || hookBypassed(name)) && t.hasSetRegistrations(name) {
		return hostSet()
	}
	probe := &scope{rels: nil, parent: parent, catalog: db, allowSubquery: true, ctes: ctes, hints: scopeHints{lateralActive: true}}
	if t := reg.reservedTier(); t.setHook(name) == hookNone && !t.isSetReturningName(name) {
		// Resolve the call itself, including named arguments, host hooks and aggregate errors.
		call := exprNode{Kind: exprFuncCall, Pos: namePos, FuncCall: &funcCallExpr{Name: name, Args: args, ArgNames: argNames}}
		node, ty, err := resolve(probe, call, nil, &aggCtx{}, ptypes)
		if err != nil {
			return nil, nil, err
		}
		if err := noColumnDefinitions(name, columnDefs); err != nil {
			return nil, nil, err
		}
		col, err := typeFromResolved(ty)
		if err != nil {
			return nil, nil, err
		}
		table := db.srfTable(name, alias, col)
		if ty.collatable() {
			d, err := deriveCollation(probe, call)
			if err != nil {
				return nil, nil, err
			}
			setSyntheticCollation(&table.Columns[0], d)
		}
		return table, &srfPlan{kind: srfScalar, args: []*rExpr{node}}, nil
	}
	var tbl *catTable
	var sp *srfPlan
	_, _, err := hostOperandStep(probe, name, args, setReturningFamilies(reg.reservedTier(), name),
		func(ops []exprNode) (*rExpr, resolvedType, error) {
			a := args
			if ops != nil {
				a = make([]*exprNode, len(ops))
				for i := range ops {
					a[i] = &ops[i]
				}
			}
			t, p, err := db.resolveSRFAsWritten(name, a, argNames, alias, columnDefs, parent, ctes, ptypes)
			if err == nil {
				tbl, sp = t, p
			}
			return nil, resolvedType{}, err
		}, &aggCtx{}, ptypes)
	if err != nil {
		if isUndefinedFunction(err) && reg.hasSetFunction(name) {
			return hostSet()
		}
		return nil, nil, err
	}
	return tbl, sp, nil
}

// starTableFunction is the error of a table function called `name(*)` (PostgreSQL's call of name()
// with no arguments, aggregates.md §5): a set-returning name resolved with no arguments is 42883 when
// that fails ("function name() does not exist") and 42809 when it resolves; any other name is the
// expression call's error (42809 for a scalar function of no arguments, 42803 for an aggregate).
func (db *engine) starTableFunction(name string, parent *scope, ctes []*cteBinding, ptypes *paramTypes) error {
	reg := db.hostRegistry()
	if reg.reservedTier().isSetReturningName(name) || reg.hasSetFunction(name) {
		_, _, err := db.resolveSRF(name, 0, nil, nil, nil, nil, parent, ctes, ptypes)
		if err == nil {
			return starOnNonAggregate(name)
		}
		if isUndefinedFunction(err) {
			return noZeroArgFunction(name)
		}
		return err
	}
	argScope := &scope{rels: nil, parent: parent, catalog: db, allowSubquery: true, ctes: ctes, hints: scopeHints{lateralActive: true}}
	call := exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: name, Star: true}}
	if _, _, err := resolve(argScope, call, nil, &aggCtx{}, ptypes); err != nil {
		return err
	}
	return starOnNonAggregate(name)
}

// resolveSRFAsWritten is resolveSRF over the arguments as given.
func (db *engine) resolveSRFAsWritten(name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	// The args see only params/outer — never sibling FROM tables (non-LATERAL); CTE bindings are
	// inherited so an arg subquery can reference a CTE (cte.md §2). Arguments are resolved with
	// PostgreSQL's p_lateral_active set, so a hint never suggests LATERAL from here (error-fields.md
	// §11.8).
	argScope := &scope{rels: nil, parent: parent, catalog: db, allowSubquery: true, ctes: ctes, hints: scopeHints{lateralActive: true}}
	// A name a resolver hook is registered with (builtin-registration.md §7 step 6b) is typed by the
	// hook; the registry answers which hook owns the call.
	if hook := db.hostRegistry().reservedTier().setHook(name); hook != hookNone {
		return runSetHook(hook, db, name, args, argNames, alias, columnDefs, argScope, ptypes)
	}
	if err := noNamedNoColumnDefinitions(name, argNames, columnDefs); err != nil {
		return nil, nil, err
	}
	return nil, nil, newError(UndefinedFunction, "function does not exist: "+name).hinted(hintFunctionNoMatch)
}

func (db *engine) domainColumnCollation(du *domainUse) string {
	if du != nil {
		return db.readSnap().domain(du.Name).Collation
	}
	return ""
}

// domainRecordColumn resolves a domain declaration in a record or JSON_TABLE list. Keep
// the declaration on the synthetic column while the generator works with its erased base.
func (db *engine) domainRecordColumn(name, typeName string, tm *typeMod, scalarOnly bool) (*catColumn, error) {
	er, err := db.readSnap().eraseDecl(typeName, tm)
	if er == nil || err != nil {
		return nil, err
	}
	db.traceType(er.Domain.Name)
	d := db.readSnap().domain(er.Domain.Name)
	ty := d.Type
	if er.Domain.Element {
		ty = arrayT(ty)
	}
	if _, scalar := ty.AsScalar(); scalarOnly && !scalar && !ty.Host.preloaded() {
		return nil, newError(FeatureNotSupported, "a non-scalar JSON record column is not supported yet")
	}
	return &catColumn{Name: name, Type: ty, Domain: &er.Domain, Decimal: d.Decimal, VarcharLen: d.VarcharLen, Temporal: d.Temporal, Collation: d.Collation}, nil
}

// assignRecordColumn checks a field produced by a typed source (unnest, a host, or JSON_TABLE).
// A domain's base modifier applies before its constraints, as on a table-column assignment.
func (db *engine) assignRecordColumn(c *catColumn, v Value, rng *stmtRng, m *costMeter) (Value, error) {
	if c.Domain != nil {
		ct := resolveColType(c.Type, db.readSnap().types, db.readSnap().enums)
		var err error
		v, err = coerceForStore(v, ct, columnTypmod(c), false, c.Name, db.meteredInputZone(m))
		if err != nil {
			return Value{}, err
		}
	}
	if c.Domain != nil || c.Type.IsComposite() || c.Type.IsArray() {
		if err := db.enforceColumnDomain(c, v, rng, m); err != nil {
			return Value{}, err
		}
	}
	return v, nil
}

// resolveJSONRecord resolves a json/jsonb RECORD-returning SRF (R1 — json[b]_to_record /
// json[b]_to_recordset, json-table.md §2): the one argument is a json/jsonb document; the output
// columns come from the C0 col-def list `AS t(col type, …)` (required — else 42601). The synthetic
// table's columns are the declared types (a composite/array column type is a deferred 0A000), and
// the srfPlan carries them as recordCols so the row generator can map members → columns by name.
func (db *engine) resolveJSONRecord(name string, jsonb, set bool, args []*exprNode, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if len(args) != 1 {
		return nil, nil, noFuncOverload(name)
	}
	want := hostSig(jsonHostType)
	if jsonb {
		want = hostSig(jsonbHostType)
	}
	forbidden := &aggCtx{}
	r, t, err := resolveAdopting(argScope, *args[0], want, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	ok := t.kind == rtNull || (jsonb && t.isJsonb()) || (!jsonb && t.isJson())
	if !ok {
		return nil, nil, noFuncOverload(name)
	}
	if columnDefs == nil {
		return nil, nil, newError(SyntaxError,
			"a column definition list is required for function "+name)
	}
	if err := checkColdefNames(columnDefs); err != nil {
		return nil, nil, err
	}
	columns := make([]catColumn, 0, len(columnDefs))
	for _, d := range columnDefs {
		if col, err := db.domainRecordColumn(d.Name, d.TypeName, d.TypeMod, true); err != nil {
			return nil, nil, err
		} else if col != nil {
			columns = append(columns, *col)
			continue
		}
		// A composite/array column type in the col-def list is a deferred 0A000 follow-on.
		if strings.HasSuffix(d.TypeName, "[]") || db.compositeType(d.TypeName) != nil ||
			db.readSnap().enumType(d.TypeName) != nil {
			return nil, nil, newError(FeatureNotSupported,
				"a composite/array column in a record column-definition list is not supported yet")
		}
		bt, tm, err := resolveBuiltinDecl(d.TypeName, d.TypeMod)
		if err != nil {
			return nil, nil, err
		}
		columns = append(columns, catColumn{Name: d.Name, Type: bt, Decimal: tm.Decimal, VarcharLen: tm.VarcharLen, Temporal: tm.Temporal})
	}
	tname := name
	if alias != nil {
		tname = *alias
	}
	table := &catTable{Name: tname, Columns: columns}
	kind := srfJSONRecord
	if set {
		kind = srfJSONRecordset
	}
	return table, &srfPlan{kind: kind, args: []*rExpr{r}, recordCols: columns}, nil
}

// resolveJSONPopulate resolves a json/jsonb POPULATE-RECORD SRF (R2 — json[b]_populate_record(set),
// json-table.md §2): the FIRST argument is a (typically NULL) value whose COMPOSITE TYPE supplies
// the output column shape; the SECOND is the json/jsonb document. Reuses the R1 row machinery
// (srfJSONRecord(set)) — only the column source differs (a composite type vs a col-def list). A
// non-composite first argument → 42804; an anonymous record base → 0A000.
func (db *engine) resolveJSONPopulate(name string, jsonb, set bool, args []*exprNode, alias *string, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if len(args) != 2 {
		return nil, nil, noFuncOverload(name)
	}
	forbidden := &aggCtx{}
	// The base argument's COMPOSITE type fixes the columns, and its VALUE is the row the JSON
	// members overwrite (json-table.md §2): a member missing from the document keeps the base
	// field (NULL when the base is NULL, the usual `NULL::type` call).
	base, bt, err := resolve(argScope, *args[0], nil, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	if bt.kind != rtComposite {
		return nil, nil, newError(DatatypeMismatch,
			"the first argument of "+name+" must be a composite type")
	}
	// A named composite supplies the columns; an anonymous record base is 0A000.
	if !bt.comp.named {
		return nil, nil, newError(FeatureNotSupported, "an anonymous record base is not supported yet")
	}
	ctype := db.compositeType(bt.comp.name)
	if ctype == nil {
		return nil, nil, newError(UndefinedObject, "composite type no longer exists")
	}
	columns := make([]catColumn, 0, len(ctype.Fields))
	for _, f := range ctype.Fields {
		columns = append(columns, catColumn{Name: f.Name, Type: f.Type, Domain: f.Domain, Decimal: f.Decimal, VarcharLen: f.VarcharLen, Temporal: f.Temporal, Collation: db.domainColumnCollation(f.Domain)})
	}
	// The SECOND argument is the json/jsonb document.
	want := hostSig(jsonHostType)
	if jsonb {
		want = hostSig(jsonbHostType)
	}
	r, dt, err := resolveAdopting(argScope, *args[1], want, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	ok := dt.kind == rtNull || (jsonb && dt.isJsonb()) || (!jsonb && dt.isJson())
	if !ok {
		return nil, nil, noFuncOverload(name)
	}
	tname := name
	if alias != nil {
		tname = *alias
	}
	// The relation's columns are a copy: an alias list `AS x(a, b)` renames them, while the row
	// generator still maps the document's members to the composite's own field names.
	table := &catTable{Name: tname, Columns: slices.Clone(columns)}
	kind := srfJSONRecord
	if set {
		kind = srfJSONRecordset
	}
	// The SRF args are the json DOCUMENT then the BASE row (the R1 `_to_record` forms have only the
	// document); the R1 row generator fills the base row's fields from the document's members.
	return table, &srfPlan{kind: kind, args: []*rExpr{r, base}, recordCols: columns}, nil
}

// resolveJSONTable resolves a JSON_TABLE(ctx, path COLUMNS (…)) source (T1, json-table.md §3) → its
// synthetic relation (the flattened columns), the `[ctx]` arg, and the resolved jtPlan. The ctx /
// root path see only params + the lateral prefix (never sibling columns of THIS relation) — an
// empty-local-rels scope chained to `parent`, exactly like an SRF (grammar.md §44).
func (db *engine) resolveJSONTable(jt *jsonTable, alias *string, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	// Arguments are resolved with PostgreSQL's p_lateral_active set, so a hint never suggests LATERAL
	// from here (error-fields.md §11.8).
	argScope := &scope{rels: nil, parent: parent, catalog: db, allowSubquery: true, ctes: ctes, hints: scopeHints{lateralActive: true}}
	forbidden := &aggCtx{}
	// The context item (json / jsonb / text, coerced to a jsonb document at eval).
	rctx, ctxTy, err := resolveUnder(argScope, *jt.Ctx, jsonbRT, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case ctxTy.isJsonb(), ctxTy.isJson(), ctxTy.kind == rtText, ctxTy.kind == rtNull:
		// ok
	default:
		return nil, nil, newError(DatatypeMismatch,
			fmt.Sprintf("the context item of JSON_TABLE must be json/jsonb/text, not %s", rtName(ctxTy)))
	}
	// The root path — a constant jsonpath (a string literal compiles to a reConstJsonPath node).
	rpath, pathTy, err := resolveUnder(argScope, *jt.Path, jsonpathRT, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	if !pathTy.isJsonPath() {
		return nil, nil, newError(DatatypeMismatch, "the path of JSON_TABLE must be a constant jsonpath")
	}
	if rpath.kind != reConstJsonPath {
		return nil, nil, newError(FeatureNotSupported, "a non-constant JSON_TABLE path is not supported")
	}
	rootPath := rpath.cText
	// The PASSING values (json-sql-functions.md §5.4) follow the context in the SRF's args.
	passing, passingNames, err := resolveJSONPassing(argScope, jt.Passing, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	// Every column name across the whole COLUMNS tree is unique (42712, PostgreSQL's
	// CheckDuplicateColumnOrPathNames, checked before the columns themselves resolve).
	if err := checkJtDuplicateNames(jt.Columns, map[string]bool{}); err != nil {
		return nil, nil, err
	}
	var outColumns []catColumn
	columns, err := db.resolveJtColumns(jt.Columns, &outColumns, argScope, ptypes)
	if err != nil {
		return nil, nil, err
	}
	tname := "json_table"
	if alias != nil {
		tname = *alias
	}
	table := &catTable{Name: tname, Columns: outColumns}
	return table, &srfPlan{
		kind:      srfJsonTable,
		args:      append([]*rExpr{rctx}, passing...),
		jsonTable: &jtPlan{rootPath: rootPath, passingNames: passingNames, width: len(outColumns), columns: columns},
	}, nil
}

// resolveJtColumns recursively resolves a JSON_TABLE COLUMNS tree, flattening the leaf columns into
// `outColumns` (pre-order, declaration order) and assigning each its flat output index. A column's ON
// EMPTY / ON ERROR `DEFAULT expr` resolves in argScope (json-sql-functions.md §5.3).
func (db *engine) resolveJtColumns(cols []jtColumn, outColumns *[]catColumn, argScope *scope, ptypes *paramTypes) ([]jtCol, error) {
	resolved := make([]jtCol, 0, len(cols))
	ordinalityFound := false // at most one FOR ORDINALITY column per COLUMNS level (PG)
	for _, col := range cols {
		switch c := col.(type) {
		case *jtColumnOrdinality:
			if ordinalityFound {
				return nil, newError(SyntaxError, "only one FOR ORDINALITY column is allowed")
			}
			ordinalityFound = true
			idx := len(*outColumns)
			*outColumns = append(*outColumns, newJtColumn(c.Name, scalarT(scalarInt32), nil))
			resolved = append(resolved, &jtColOrdinality{idx: idx})
		case *jtColumnRegular:
			column, err := db.jtScalarColumn(c.Name, c.TypeName, c.Array)
			if err != nil {
				return nil, err
			}
			st := column.Type
			if !c.KeepQuotes {
				return nil, newError(FeatureNotSupported, "JSON_TABLE OMIT QUOTES is not supported yet")
			}
			query := st.IsJson() || st.IsJsonb()
			if !query && c.Wrapper != jWWithout {
				return nil, newError(FeatureNotSupported, "a WRAPPER on a scalar JSON_TABLE column is not supported yet")
			}
			compiled, err := jtCompilePath(c.Path, c.Name, db.session.env.propertyTable())
			if err != nil {
				return nil, err
			}
			idx := len(*outColumns)
			*outColumns = append(*outColumns, column)
			onEmpty, onEmptyDefault, err := resolveJSONBehavior(argScope, c.OnEmpty, jOBNull, st, ptypes)
			if err != nil {
				return nil, err
			}
			onError, onErrorDefault, err := resolveJSONBehavior(argScope, c.OnError, jOBNull, st, ptypes)
			if err != nil {
				return nil, err
			}
			resolved = append(resolved, &jtColRegular{
				idx:            idx,
				returning:      st,
				column:         column,
				path:           compiled,
				query:          query,
				wrapper:        c.Wrapper,
				onEmpty:        onEmpty,
				onError:        onError,
				onEmptyDefault: onEmptyDefault,
				onErrorDefault: onErrorDefault,
			})
		case *jtColumnExists:
			column, err := db.jtScalarColumn(c.Name, c.TypeName, c.Array)
			if err != nil {
				return nil, err
			}
			st := column.Type
			compiled, err := jtCompilePath(c.Path, c.Name, db.session.env.propertyTable())
			if err != nil {
				return nil, err
			}
			idx := len(*outColumns)
			*outColumns = append(*outColumns, column)
			resolved = append(resolved, &jtColExists{
				column:    column,
				idx:       idx,
				returning: st,
				path:      compiled,
				onError:   jtBehavior(c.OnError, jOBFalse),
			})
		case *jtColumnNested:
			compiled, err := compile(c.Path, db.session.env.propertyTable())
			if err != nil {
				return nil, err
			}
			nested, err := db.resolveJtColumns(c.Columns, outColumns, argScope, ptypes)
			if err != nil {
				return nil, err
			}
			resolved = append(resolved, &jtColNested{path: compiled.Render(), columns: nested})
		default:
			panic("resolveJtColumns: unknown JtColumn kind")
		}
	}
	return resolved, nil
}

// resolveGenerateSeries resolves generate_series(start, stop[, step]) (spec/design/functions.md
// §10): 2 or 3 integer or decimal args, or the timestamp forms (resolveTimestampSeries); a wrong
// arity/type is 42883. The produced column is typed at the PROMOTED integer type of the args (PG), or
// decimal when any arg is a decimal (the numeric overload); a NULL-typed arg contributes no width.
// All-NULL defaults i64.
func (db *engine) resolveGenerateSeries(args []*exprNode, alias *string, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if len(args) < 2 || len(args) > 4 {
		return nil, nil, noFuncOverload("generate_series")
	}
	int64Ctx := scalarInt64
	forbidden := &aggCtx{}
	rargs := make([]*rExpr, len(args))
	types := make([]resolvedType, len(args))
	// With a step, a string literal or a parameter waits for the typed arguments, which select the
	// integer or the timestamp form (rargs nil); a parameter an earlier occurrence typed counts as one.
	if len(args) > 2 {
		temporal := len(args) == 4
		for i, a := range args {
			switch {
			case isStringLiteral(*a):
				continue
			case a.Kind == exprParam:
				idx := int(a.Param) - 1
				if idx >= len(ptypes.types) || ptypes.types[idx] == nil {
					continue
				}
				types[i] = resolvedOfParamType(*ptypes.types[idx])
			default:
				var err error
				if rargs[i], types[i], err = resolve(argScope, *a, nil, forbidden, ptypes); err != nil {
					return nil, nil, err
				}
			}
			t := types[i]
			temporal = temporal || t.isTimestamp() || t.isTimestamptz() || t.isInterval()
		}
		if temporal {
			return db.resolveTimestampSeries(args, rargs, types, alias, argScope, ptypes)
		}
	}
	var result scalarType
	haveResult, numeric := false, false
	for i, a := range args {
		if rargs[i] == nil {
			// An integer literal keeps its own type (types.md §6: generate_series(1, 3) is i32, as in
			// PostgreSQL); a parameter takes i64.
			var ctx *scalarType
			if a.Kind == exprParam {
				ctx = &int64Ctx
			}
			var err error
			if rargs[i], types[i], err = resolve(argScope, *a, ctx, forbidden, ptypes); err != nil {
				return nil, nil, err
			}
		}
		t := types[i]
		switch t.kind {
		case rtInt:
			if !haveResult || t.intTy.Rank() > result.Rank() {
				result = t.intTy
				haveResult = true
			}
		case rtDecimal:
			// A decimal argument selects the numeric overload; integers promote to it.
			numeric = true
		case rtNull:
			// An untyped NULL/param adapts and contributes no width.
		default:
			return nil, nil, noFuncOverload("generate_series")
		}
	}
	if numeric {
		result = scalarDecimal
	} else if !haveResult {
		result = scalarInt64
	}
	return db.srfTable("generate_series", alias, scalarT(result)), &srfPlan{kind: srfGenerateSeries, args: rargs}, nil
}

// resolveTimestampSeries resolves the timestamp forms of generate_series (functions.md §10): start and
// stop of one of timestamp / timestamptz, an interval step, and, for timestamptz only, a zone name.
// rargs and types are the arguments already resolved; an entry left nil in rargs is a string literal or
// $N, read here as its slot's type. With neither bound typed they are timestamptz, the preferred type of
// PostgreSQL's date/time category, which is also the only choice beside a zone. Anything else, a date
// bound included, is 42883.
func (db *engine) resolveTimestampSeries(args []*exprNode, rargs []*rExpr, types []resolvedType, alias *string, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	bound, col := timestamptzRT, timestamptzT()
	if len(args) == 3 && (types[0].isTimestamp() || types[1].isTimestamp()) {
		bound, col = timestampRT, timestampT()
	}
	slots := []resolvedType{bound, bound, intervalRT, {kind: rtText}}
	for i, a := range args {
		if rargs[i] == nil {
			r, t, err := resolveArgAdopting(argScope, *a, slots[i], &aggCtx{}, ptypes)
			if err != nil {
				return nil, nil, err
			}
			rargs[i], types[i] = r, t
		}
		if i == 3 {
			rargs[i], types[i] = textOperand(rargs[i], types[i])
		}
		if types[i].kind != rtNull && !resolvedTypeEqual(types[i], slots[i]) {
			return nil, nil, noFuncOverload("generate_series")
		}
	}
	return db.srfTable("generate_series", alias, col), &srfPlan{kind: srfGenerateSeries, args: rargs}, nil
}

// resolveUnnest resolves unnest(anyarray) (spec/design/array-functions.md §9, §13): the single
// argument must be an array (binding ELEM := its element type, the produced column's type), else
// 42883 (a non-array, e.g. unnest(5)). A bare untyped NULL argument leaves ELEM undeterminable →
// 42P18 (jed's polymorphic posture, like array_append(NULL, NULL)); a typed NULL array
// (NULL::i32[]) resolves and yields zero rows at exec. ELEM may be a scalar OR a composite (AF7 —
// unnest(composite[])): the synthetic column is typed at the bound element type directly
// (typeFromResolved), so a composite array produces composite rows. An anonymous-record element
// (unnest(ARRAY[ROW(…)])) makes unnest a function returning record, which in FROM needs a
// column-definition list (AS u(a i32, b text)) — without one 42601, as in PostgreSQL (composite.md
// §13); with one the relation has the declared columns (resolveUnnestRecord). A list on any other
// unnest is 42601.
func (db *engine) resolveUnnest(args []*exprNode, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	if columnDefs != nil && len(args) > 1 {
		return nil, nil, newError(SyntaxError,
			"UNNEST() with multiple arguments cannot have a column definition list")
	}
	if len(args) != 1 {
		return nil, nil, noFuncOverload("unnest")
	}
	forbidden := &aggCtx{}
	r, t, err := resolve(argScope, *args[0], nil, forbidden, ptypes)
	if err != nil {
		return nil, nil, err
	}
	switch t.kind {
	case rtArray:
		if t.elem.kind == rtComposite && !t.elem.comp.named {
			if columnDefs == nil {
				return nil, nil, newError(SyntaxError,
					`a column definition list is required for functions returning "record"`)
			}
			table, err := db.resolveUnnestRecord(t.elem.comp, columnDefs, alias)
			if err != nil {
				return nil, nil, err
			}
			return table, &srfPlan{kind: srfUnnestRecord, args: []*rExpr{r}, recordCols: table.Columns}, nil
		}
		if columnDefs != nil {
			if t.elem.kind == rtComposite {
				return nil, nil, newError(SyntaxError,
					"a column definition list is redundant for a function returning a named composite type")
			}
			return nil, nil, newError(SyntaxError,
				`a column definition list is only allowed for functions returning "record"`)
		}
		elemTy, err := typeFromResolved(*t.elem)
		if err != nil {
			return nil, nil, err
		}
		table := db.srfTable("unnest", alias, elemTy)
		// The column carries the array's collation as an implicit one, like a derived-table column
		// (spec/design/collation.md §1 "A text[] carries its elements' collation").
		if t.collatable() {
			d, err := deriveCollation(argScope, *args[0])
			if err != nil {
				return nil, nil, err
			}
			setSyntheticCollation(&table.Columns[0], d)
		}
		return table, &srfPlan{kind: srfUnnest, args: []*rExpr{r}}, nil
	case rtNull:
		return nil, nil, indeterminatePoly()
	default:
		return nil, nil, noFuncOverload("unnest")
	}
}

// resolveUnnestRecord builds the relation of unnest(record[]) AS u(c type, …) (composite.md §13): one
// column per declared entry, typed as declared. The anonymous record's field list is static, so the
// declared shape is checked against it here, at plan time: a different field count, or a field whose
// type differs from its column's, is 42804 (PostgreSQL's "function return row and query-specified
// return row do not match", which it raises at the first non-NULL element). Integer widths are
// interchangeable — jed's unconstrained integer literal is i64 where PostgreSQL's is int4 — and a value
// outside a narrower declared integer type is 22003 at execution. A duplicate column name is 42701; a
// type modifier is accepted and not enforced (PostgreSQL's binary-coercible match neither checks nor
// applies it).
func (db *engine) resolveUnnestRecord(rec *compositeRType, defs []typeFieldDef, alias *string) (*catTable, error) {
	if err := checkColdefNames(defs); err != nil {
		return nil, err
	}
	columns := make([]catColumn, 0, len(defs))
	for _, d := range defs {
		col, err := db.resolveRecordColumn(d)
		if err != nil {
			return nil, err
		}
		columns = append(columns, col)
	}
	const mismatch = "function return row and query-specified return row do not match"
	if len(rec.fields) != len(columns) {
		plural := "s"
		if len(rec.fields) == 1 {
			plural = ""
		}
		return nil, newError(DatatypeMismatch, mismatch).
			withDetail(fmt.Sprintf("Returned row contains %d attribute%s, but query expects %d.",
				len(rec.fields), plural, len(columns)))
	}
	for i, f := range rec.fields {
		fty, err := typeFromResolved(f.ty)
		if err != nil {
			return nil, err
		}
		if !recordFieldFits(fty, columns[i].Type) {
			return nil, newError(DatatypeMismatch, mismatch).
				withDetail(fmt.Sprintf("Returned type %s at ordinal position %d, but query expects %s.",
					rtName(f.ty), i+1, rtName(resolvedTypeOfCol(columns[i].Type, db.readSnap()))))
		}
	}
	tname := "unnest"
	if alias != nil {
		tname = *alias
	}
	return &catTable{Name: tname, Columns: columns}, nil
}

func (db *engine) resolveRecordColumn(d typeFieldDef) (catColumn, error) {
	col, err := db.domainRecordColumn(d.Name, d.TypeName, d.TypeMod, false)
	if err != nil {
		return catColumn{}, err
	}
	if col != nil {
		return *col, nil
	}
	ty, err := db.resolveColdefType(d)
	return catColumn{Name: d.Name, Type: ty}, err
}

// resolveColdefType is the type of one column-definition-list entry of unnest(record[]): a scalar
// (its type modifier dropped), a range, a named composite, or an array of a scalar or composite. An
// unknown name is 42704.
func (db *engine) resolveColdefType(d typeFieldDef) (dataType, error) {
	named := func(n string) (dataType, error) {
		if _, ok := builtinTypeNamed(n); ok {
			bt, _, err := resolveBuiltinDecl(n, nil)
			if err != nil {
				return dataType{}, err
			}
			return bt, nil
		}
		if rdesc, ok := rangeByName(n); ok {
			return rangeT(rangeElemOf(rdesc).dataType()), nil
		}
		if ut, ok := db.readSnap().userType(n); ok {
			return ut, nil
		}
		return dataType{}, newError(UndefinedObject, "type does not exist: "+n)
	}
	if base, ok := strings.CutSuffix(d.TypeName, "[]"); ok {
		elem, err := named(base)
		if err != nil {
			return dataType{}, err
		}
		return arrayT(elem), nil
	}
	if _, ok := builtinTypeNamed(d.TypeName); ok {
		// Validate the modifier as a column's would be, then drop it.
		if _, _, err := resolveBuiltinDecl(d.TypeName, d.TypeMod); err != nil {
			return dataType{}, err
		}
	}
	return named(d.TypeName)
}

// checkColdefNames rejects a duplicate name in a FROM-clause column-definition list — 42701,
// PostgreSQL's "column name … specified more than once" (json-table.md §1, composite.md §13).
func checkColdefNames(defs []typeFieldDef) error {
	for i, d := range defs {
		for _, p := range defs[:i] {
			if p.Name == d.Name {
				return newError(DuplicateColumn, fmt.Sprintf("column name \"%s\" specified more than once", d.Name))
			}
		}
	}
	return nil
}

// recordFieldFits reports whether an anonymous record's field of type field may fill a declared column
// of type decl (composite.md §13): the same type, or integers of any widths — also as array elements.
func recordFieldFits(field, decl dataType) bool {
	switch {
	case field.Array != nil || decl.Array != nil:
		return field.Array != nil && decl.Array != nil && recordFieldFits(*field.Array, *decl.Array)
	case field.Range != nil || decl.Range != nil:
		if field.Range == nil || decl.Range == nil {
			return false
		}
		fe, fok := rangeElemOfType(*field.Range)
		de, dok := rangeElemOfType(*decl.Range)
		return fok && dok && fe == de
	case field.Comp != nil || decl.Comp != nil:
		return field.Comp != nil && decl.Comp != nil && field.Comp.Name == decl.Comp.Name
	case field.Enum != nil || decl.Enum != nil:
		return field.Enum != nil && decl.Enum != nil && field.Enum.Name == decl.Enum.Name
	case field.Record != nil || decl.Record != nil:
		return false
	case field.hostPath() || decl.hostPath():
		// A type with no scalar member (uuid, bytea, json, jsonb, a host type) is its entry: the same
		// one, not merely one stored the same way (builtin-registration.md §3.6 item 5).
		return field.hostPath() && decl.hostPath() && field.Host.Name == decl.Host.Name &&
			field.Host.ComponentID == decl.Host.ComponentID
	}
	return field.Scalar == decl.Scalar || (field.Scalar.IsInteger() && decl.Scalar.IsInteger())
}

// checkRecordFieldValue range-checks one record field value against its declared column type: an
// integer (also an integer array's elements) outside a narrower declared width is 22003
// (composite.md §13).
func checkRecordFieldValue(v Value, decl dataType) error {
	switch {
	case v.kind == ValInt && decl.IsInteger():
		if !decl.Scalar.InRange(v.num) {
			return overflowErr(decl.Scalar)
		}
	case v.kind == ValArray && decl.Array != nil:
		for _, e := range v.arrayVal().Elements {
			if err := checkRecordFieldValue(e, *decl.Array); err != nil {
				return err
			}
		}
	}
	return nil
}

// srfTable builds a set-returning function's SYNTHETIC one-column relation (spec/design/functions.md
// §10). The table's Name is the function name (the un-aliased label fallback); the lone column's
// NAME is srfColumnName's, and its TYPE is colTy (the promoted integer for generate_series, the
// bound element type for unnest). The relation is marked as a scalar function's, so its label also
// works as a whole-row reference to its column (scope.resolveBare).
func (db *engine) srfTable(funcName string, alias *string, colTy dataType) *catTable {
	return &catTable{
		Name:       funcName,
		Columns:    []catColumn{{Name: srfColumnName(db.hostRegistry().reservedTier(), funcName, alias), Type: colTy}},
		ScalarFunc: true,
	}
}

// srfColumnName is a single-column SRF's output column name — PostgreSQL's
// chooseScalarFunctionAlias, driven by the catalog's column/column_source (functions.md §10): a
// function with a named OUT parameter (jsonb_array_elements → value) is named by it even under a
// table alias; any other is named by the table alias when one is given, else by the function name.
// A column-alias list renames the result afterwards (applySRFColumnAliases).
func srfColumnName(t *reservedTier, funcName string, alias *string) string {
	for _, d := range t.setReturningRows(funcName) {
		if d.Name != funcName {
			continue
		}
		if d.ColumnSource == "out_param" {
			return d.Column
		}
		break
	}
	if alias != nil {
		return *alias
	}
	return funcName
}

// applySRFColumnAliases applies a table function's optional rename-only column-alias list
// (grammar.md §35). Names replace fixed synthetic output columns left-to-right; a shorter list is a
// partial rename, while a longer list is PostgreSQL's 42P10 invalid-column-reference error.
func applySRFColumnAliases(table *catTable, relationName string, aliases []string) error {
	if aliases == nil {
		return nil
	}
	if len(aliases) > len(table.Columns) {
		return newError(InvalidColumnReference, fmt.Sprintf(
			"table \"%s\" has %d columns available but %d columns specified",
			relationName, len(table.Columns), len(aliases),
		))
	}
	for i, alias := range aliases {
		table.Columns[i].Name = alias
	}
	return nil
}

// srfCol is one fixed column of a multi-column SRF synthetic table (its name + type).
type srfCol struct {
	name string
	ty   dataType
}

// srfTableCols builds a MULTI-COLUMN synthetic table for a set-returning function (C0,
// json-table.md §1) — the generalization of srfTable to N named/typed columns. The column NAMES are
// fixed by the function (e.g. jsonb_each → key, value); the FROM alias renames the RELATION (the
// table Name), not its columns. Used by json[b]_each[_text] (and, with a col-def list, the record
// functions).
func srfTableCols(funcName string, alias *string, cols []srfCol) *catTable {
	name := funcName
	if alias != nil {
		name = *alias
	}
	columns := make([]catColumn, len(cols))
	for i, c := range cols {
		columns[i] = catColumn{Name: c.name, Type: c.ty}
	}
	return &catTable{Name: name, Columns: columns}
}

// srfKindName is the catalog name of a json two-column SRF, for its non-object error message.
func srfKindName(kind srfKind) string {
	switch kind {
	case srfJsonbEach:
		return "jsonb_each"
	case srfJsonbEachText:
		return "jsonb_each_text"
	default:
		panic("srfKindName is only for the json two-column SRFs")
	}
}

// catalogRelKind classifies a relation name as a built-in catalog relation (introspection.md §5):
// the jed_-prefixed relation family, by exact name (identifier resolution folds case; grammar.md §3
// leaves no quoted escape). Built-in names resolve in every database's relation namespace, checked
// AFTER a statement-local CTE (a CTE shadows a catalog relation — PG-matching, oracle-checked) and
// BEFORE the user catalog (post-I0 the two can never collide; for a pre-reservation legacy file
// the built-in wins and the user relation is unreachable by name — §5).
func catalogRelKind(name string) (srfKind, bool) {
	switch name {
	case "jed_tables":
		return srfJedTables, true
	case "jed_columns":
		return srfJedColumns, true
	case "jed_indexes":
		return srfJedIndexes, true
	case "jed_constraints":
		return srfJedConstraints, true
	case "jed_statistics":
		return srfJedStatistics, true
	case "jed_sequences":
		return srfJedSequences, true
	case "jed_types":
		return srfJedTypes, true
	case "jed_type_fields":
		return srfJedTypeFields, true
	case "jed_views":
		return srfJedViews, true
	case "jed_matviews":
		return srfJedMatviews, true
	case "jed_functions":
		return srfJedFunctions, true
	case "jed_operators":
		return srfJedOperators, true
	case "jed_aggregates":
		return srfJedAggregates, true
	case "jed_casts":
		return srfJedCasts, true
	}
	return 0, false
}

// indexMethodName is the access-method name rendered by jed_indexes.method (introspection.md §5.1):
// the PostgreSQL amname spelling of the index kind.
func indexMethodName(kind indexKind) string {
	switch kind {
	case indexGin:
		return "gin"
	case indexGist:
		return "gist"
	default:
		return "btree"
	}
}

// exclusionOpSymbol is the operator symbol rendered by jed_constraints.operators (introspection.md
// §5.1): the WITH operator of an EXCLUDE element as written.
func exclusionOpSymbol(el exclusionElement) string {
	return el.symbol()
}

// isCatalogRelName reports whether name is a built-in catalog relation (introspection.md §5).
// The write paths use it to reject a catalog relation as a mutation/DDL target (42809 — a catalog
// relation is read-only, introspection.md §5); the privilege gate uses it so a built-in is
// SELECT-gated exactly like a user table under an explicit-grant session envelope.
func isCatalogRelName(name string) bool { _, ok := catalogRelKind(name); return ok }

// checkCatalogRelWrite rejects a mutation target (INSERT / UPDATE / DELETE / CREATE INDEX ON)
// naming a built-in catalog relation: 42809 wrong_object_type, `cannot modify system relation`
// (introspection.md §5 — the relations are read-only computed views of the catalog). Checked by
// NAME, before qualifier validation: the built-in resolves in every database's namespace, so the
// rejection is scope-independent.
func checkCatalogRelWrite(name string) error {
	if isCatalogRelName(name) {
		return newError(WrongObjectType,
			`cannot modify system relation "`+name+`"`)
	}
	return nil
}

// catalogRelTable builds the FIXED synthetic schema of a catalog relation (introspection.md §5).
// Unlike an SRF's single-column alias rule, a FROM alias renames the RELATION only — the column
// names are part of the introspection surface. Growth is by ADDING columns (consumers select by
// name, not position — §5).
func catalogRelTable(kind srfKind) *catTable {
	textArr := arrayT(scalarT(scalarText)) // a text[] member-list column (introspection.md §5.1)
	switch kind {
	case srfJedTables:
		return &catTable{Name: "jed_tables", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedColumns:
		return &catTable{Name: "jed_columns", Columns: []catColumn{
			{Name: "table_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "ordinal", Type: scalarT(scalarInt32), NotNull: true},
			{Name: "type", Type: scalarT(scalarText), NotNull: true},
			{Name: "not_null", Type: scalarT(scalarBool), NotNull: true},
			{Name: "pk_ordinal", Type: scalarT(scalarInt32)},
			// The DEFAULT as canonical SQL text; NULL for none (introspection.md §5).
			{Name: "column_default", Type: scalarT(scalarText)},
			// 'ALWAYS' / 'BY DEFAULT' for an identity column, else NULL (introspection.md §5).
			{Name: "identity_generation", Type: scalarT(scalarText)},
			// A generated column's canonical expression text, else NULL (generated-columns.md §7).
			{Name: "generation_expression", Type: scalarT(scalarText)},
			// 'STORED' / 'VIRTUAL' for a generated column, else NULL (generated-columns.md §7).
			{Name: "generation_kind", Type: scalarT(scalarText)},
		}}
	case srfJedIndexes:
		return &catTable{Name: "jed_indexes", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "table_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "columns", Type: textArr, NotNull: true},
			{Name: "is_unique", Type: scalarT(scalarBool), NotNull: true},
			{Name: "method", Type: scalarT(scalarText), NotNull: true},
			// A partial index's predicate canonical text; NULL for a non-partial index (indexes.md §9).
			{Name: "predicate", Type: scalarT(scalarText)},
			// Per key element, parallel to columns: whether it is DESC, and whether its NULLs sort first
			// (indexes.md §11 — PostgreSQL's pg_index.indoption bits).
			{Name: "descending", Type: arrayT(scalarT(scalarBool)), NotNull: true},
			{Name: "nulls_first", Type: arrayT(scalarT(scalarBool)), NotNull: true},
		}}
	case srfJedConstraints:
		return &catTable{Name: "jed_constraints", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "table_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "type", Type: scalarT(scalarText), NotNull: true},
			{Name: "columns", Type: textArr},
			{Name: "expression", Type: scalarT(scalarText)},
			{Name: "ref_table", Type: scalarT(scalarText)},
			{Name: "ref_columns", Type: textArr},
			// EXCLUDE: the WITH operators in element order; NULL otherwise (introspection.md §5.1).
			{Name: "operators", Type: textArr},
			// FOREIGN KEY: the match type, 'simple' | 'full'; NULL otherwise (introspection.md §5.1).
			{Name: "match_type", Type: scalarT(scalarText)},
		}}
	case srfJedSequences:
		return &catTable{Name: "jed_sequences", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "start_value", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "min_value", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "max_value", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "increment_by", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "cycle", Type: scalarT(scalarBool), NotNull: true},
			{Name: "cache_size", Type: scalarT(scalarInt64), NotNull: true},
			// NULL until the sequence has been read (PG's pg_sequences rule — introspection.md §5.3).
			{Name: "last_value", Type: scalarT(scalarInt64)},
			// The OWNED BY link of a serial / IDENTITY column; NULL for a standalone sequence.
			{Name: "owned_by_table", Type: scalarT(scalarText)},
			{Name: "owned_by_column", Type: scalarT(scalarText)},
		}}
	case srfJedTypes:
		return &catTable{Name: "jed_types", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "kind", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedTypeFields:
		return &catTable{Name: "jed_type_fields", Columns: []catColumn{
			{Name: "type_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "ordinal", Type: scalarT(scalarInt32), NotNull: true},
			{Name: "type", Type: scalarT(scalarText), NotNull: true},
			{Name: "not_null", Type: scalarT(scalarBool), NotNull: true},
		}}
	case srfJedViews:
		return &catTable{Name: "jed_views", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
			{Name: "columns", Type: textArr, NotNull: true},
			{Name: "check_option", Type: scalarT(scalarText), NotNull: true},
			{Name: "security_barrier", Type: scalarT(scalarBool), NotNull: true},
			{Name: "security_invoker", Type: scalarT(scalarBool), NotNull: true},
		}}
	case srfJedFunctions:
		return &catTable{Name: "jed_functions", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "arguments", Type: scalarT(scalarText), NotNull: true},
			{Name: "result", Type: scalarT(scalarText), NotNull: true},
			{Name: "kernel", Type: scalarT(scalarText), NotNull: true},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedOperators:
		return &catTable{Name: "jed_operators", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "left_type", Type: scalarT(scalarText)},
			{Name: "right_type", Type: scalarT(scalarText), NotNull: true},
			{Name: "function", Type: scalarT(scalarText), NotNull: true},
			{Name: "commutator", Type: scalarT(scalarText)},
			{Name: "negator", Type: scalarT(scalarText)},
			{Name: "restrict", Type: scalarT(scalarText), NotNull: true},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedAggregates:
		return &catTable{Name: "jed_aggregates", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "arguments", Type: scalarT(scalarText), NotNull: true},
			{Name: "transition_function", Type: scalarT(scalarText)},
			{Name: "state_type", Type: scalarT(scalarText)},
			{Name: "final_function", Type: scalarT(scalarText)},
			{Name: "initial_condition", Type: scalarT(scalarText)},
			{Name: "kernel", Type: scalarT(scalarText)},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedCasts:
		return &catTable{Name: "jed_casts", Columns: []catColumn{
			{Name: "source", Type: scalarT(scalarText), NotNull: true},
			{Name: "target", Type: scalarT(scalarText), NotNull: true},
			{Name: "function", Type: scalarT(scalarText), NotNull: true},
			{Name: "context", Type: scalarT(scalarText), NotNull: true},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
		}}
	case srfJedMatviews:
		return &catTable{Name: "jed_matviews", Columns: []catColumn{
			{Name: "name", Type: scalarT(scalarText), NotNull: true},
			{Name: "definition", Type: scalarT(scalarText), NotNull: true},
			{Name: "columns", Type: textArr, NotNull: true},
			{Name: "populated", Type: scalarT(scalarBool), NotNull: true},
		}}
	default: // srfJedStatistics
		return &catTable{Name: "jed_statistics", Columns: []catColumn{
			{Name: "table_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "column_name", Type: scalarT(scalarText), NotNull: true},
			{Name: "analyzed_rows", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "is_stale", Type: scalarT(scalarBool), NotNull: true},
			{Name: "null_count", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "distinct_count", Type: scalarT(scalarInt64)},
			{Name: "sample_rows", Type: scalarT(scalarInt64), NotNull: true},
			{Name: "average_width", Type: scalarT(scalarInt64)},
			{Name: "mcv_count", Type: scalarT(scalarInt32), NotNull: true},
			{Name: "histogram_count", Type: scalarT(scalarInt32), NotNull: true},
			// GIN term-list length; NULL for a term-ineligible column (statistics.md §8).
			{Name: "term_count", Type: scalarT(scalarInt32)},
		}}
	}
}

// resolveCatalogScope validates a catalog relation's database qualifier and returns the scope
// string snapForScope resolves at exec (introspection.md §5): nil (unqualified) ⇒ "main" (the
// implicit scope); "main"/"temp" pass; any other qualifier must name a host attachment (else
// 42P01, the checkTableQualifier wording). Unlike a user table there is no per-table existence
// half — the relation exists in EVERY valid scope, so only the scope itself is validated.
func (db *engine) resolveCatalogScope(qualifier *string) (string, error) {
	if qualifier == nil {
		return "main", nil
	}
	q := *qualifier
	if q == "main" || q == "temp" {
		return q, nil
	}
	if db.attachReadSnap(q) == nil {
		return "", newError(UndefinedTable, `database "`+*qualifier+`" is not attached`)
	}
	return q, nil
}

// catalogTypeText renders a column's declared type in the CANONICAL introspection form
// (introspection.md §5): the scalar's canonical name with its typmod applied at the leaf
// (varchar(10), decimal(8,2)), a composite's name as created, a range's canonical id (i32range,
// numrange, …), and `[]` appended for an array (the typmod applies to the element: varchar(5)[]).
// This text is a compatibility surface the moment it ships — pinned by the corpus.
// declTypeText is a declaration's canonical type text: a domain use renders as the domain's name
// (posint, posint[] — domain.md §9), anything else as catalogTypeText.
func declTypeText(du *domainUse, ty dataType, dec *decimalTypmod, vlen *uint32, temporal *temporalTypmod) string {
	if du != nil {
		return du.typeText()
	}
	return catalogTypeText(ty, dec, vlen, temporal)
}

func catalogTypeText(ty dataType, dec *decimalTypmod, vlen *uint32, temporal *temporalTypmod) string {
	if ty.Array != nil {
		return catalogTypeText(*ty.Array, dec, vlen, temporal) + "[]"
	}
	if ty.Range != nil {
		elem, _ := rangeElemOfType(*ty.Range)
		return elem.rangeName()
	}
	if ty.Comp != nil {
		return ty.Comp.Name
	}
	if ty.Enum != nil {
		return ty.Enum.Name
	}
	if ty.hostPath() {
		if temporal != nil {
			// A built-in with no scalar member's precision (time(3)), as its scalar's rendered.
			return hostRefName(ty.Host) + temporalTypmodText(*temporal)
		}
		// A host use's typmod renders by typmod_out (`bounded(3)`, host-types.md §2.5).
		return hostRefName(ty.Host)
	}
	// timestamp(3), timestamptz(0), interval day to second(3), interval(2) — the canonical name with
	// PostgreSQL's format_type modifier spelling.
	if temporal != nil {
		return ty.Scalar.CanonicalName() + temporalTypmodText(*temporal)
	}
	if ty.Scalar == scalarText && vlen != nil {
		return fmt.Sprintf("varchar(%d)", *vlen)
	}
	// `bpchar(3)` — the canonical id with its length (bpchar.md §9); unbounded is `bpchar`.
	if ty.Scalar == scalarBpchar && vlen != nil {
		return fmt.Sprintf("bpchar(%d)", *vlen)
	}
	if ty.Scalar == scalarDecimal && dec != nil {
		return fmt.Sprintf("decimal(%d,%d)", dec.Precision, dec.Scale)
	}
	return ty.Scalar.CanonicalName()
}

// jedTablesRows generates the rows of the jed_tables catalog relation (introspection.md §5): one
// row per USER table of the scope's pinned catalog snapshot — the canonical (CREATE TABLE-spelled)
// name — in ascending name byte order (deterministic, no map-iteration leak; the multiset is
// the contract, order without ORDER BY stays unspecified — CLAUDE.md §8). Derived entirely from
// the resident catalog: zero page_read / storage_row_read; each produced row charges one
// generated_row AT THE SOURCE, guarded so a max_cost ceiling aborts deterministically (§13).
func (db *engine) jedTablesRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		// The attachment was valid at plan time but is gone at exec (a detached-then-reused plan).
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, t := range snap.tablesSorted() {
		// A materialized view is listed by jed_matviews, not here (introspection.md §5.5).
		if snap.matview(t.Name) != nil {
			continue
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		out = append(out, storedRow{TextValue(t.Name)})
	}
	return out, nil
}

// jedColumnsRows generates the rows of the jed_columns catalog relation (introspection.md §5): one
// row per column of every user table of the scope's snapshot, in (exact table name, ordinal)
// order. ordinal is 1-based CREATE TABLE order; type is the canonical type text (catalogTypeText);
// not_null covers a declared NOT NULL and PRIMARY KEY membership; pk_ordinal is the 1-based
// position in the PRIMARY KEY in KEY order (which may differ from declaration order —
// constraints.md §3), NULL for a non-member; column_default is the canonical DEFAULT text
// (catColumn.defaultText); identity_generation is ALWAYS / BY DEFAULT for an identity column, else
// NULL; generation_expression is a generated column's canonical expression text, else NULL, and
// generation_kind its STORED / VIRTUAL.
// The main database's views follow, in (view name, ordinal) order
// (introspection.md §5): a view column's type is the type its planned body produces, and it is
// nullable, keyless, and has no default. Cost mirrors jedTablesRows.
func (db *engine) jedColumnsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, t := range snap.tablesSorted() {
		for i, c := range t.Columns {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			pkOrdinal := NullValue()
			for k, ord := range t.PK {
				if ord == i {
					pkOrdinal = IntValue(int64(k + 1))
					break
				}
			}
			columnDefault := NullValue()
			if text, ok := c.defaultText(); ok {
				columnDefault = TextValue(text)
			}
			identityGeneration := NullValue()
			if c.Identity != nil {
				if *c.Identity == identityAlways {
					identityGeneration = TextValue("ALWAYS")
				} else {
					identityGeneration = TextValue("BY DEFAULT")
				}
			}
			generationExpression, generationKind := NullValue(), NullValue()
			if c.Generated != nil {
				generationExpression = TextValue(c.Generated.ExprText)
				generationKind = TextValue("STORED")
				if c.GeneratedVirtual {
					generationKind = TextValue("VIRTUAL")
				}
			}
			out = append(out, storedRow{
				TextValue(t.Name),
				TextValue(c.Name),
				IntValue(int64(i + 1)),
				TextValue(declTypeText(c.Domain, c.Type, c.Decimal, c.VarcharLen, c.Temporal)),
				BoolValue(c.NotNull || c.PrimaryKey),
				pkOrdinal,
				columnDefault,
				identityGeneration,
				generationExpression,
				generationKind,
			})
		}
	}
	// Views live in the main database and the session's temporary domain; an attached database's
	// views are not readable (views.md §10), so their columns are not listed.
	if sp.introspectScope == "main" || sp.introspectScope == "temp" {
		for _, v := range snap.viewsSorted() {
			// A materialized view's columns are its table half's, listed above.
			if v.Materialized {
				continue
			}
			types, err := db.viewColumnTypes(v)
			if err != nil {
				return nil, err
			}
			for i, name := range v.Columns {
				if err := m.Step(); err != nil {
					return nil, err
				}
				m.Charge(costs.GeneratedRow)
				def := NullValue()
				if d := v.viewDefault(i); d != nil {
					def = TextValue(d.ExprText)
				}
				out = append(out, storedRow{
					TextValue(v.Name),
					TextValue(name),
					IntValue(int64(i + 1)),
					TextValue(types[i]),
					BoolValue(false),
					NullValue(),
					def,
					NullValue(),
					NullValue(),
					NullValue(),
				})
			}
		}
	}
	return out, nil
}

// jedIndexesRows generates the rows of the jed_indexes catalog relation (introspection.md §5.1):
// one row per secondary index of every user table of the scope's snapshot, in (exact table
// name, then the catalog's ascending index-name order) order. columns is the text[] of indexed
// column names in index-key order (duplicates included); is_unique the catalog flag; method the
// access-method name (btree/gin/gist). Cost mirrors jedTablesRows.
func (db *engine) jedIndexesRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, t := range snap.tablesSorted() {
		for _, idx := range t.Indexes {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			// A column key shows its column name; an expression key its canonical text
			// (introspection.md §5.1) — the same columns text[] cell.
			cols := make([]Value, len(idx.Keys))
			for j, k := range idx.Keys {
				if k.Expr != nil {
					cols[j] = TextValue(k.Expr.ExprText)
				} else {
					cols[j] = TextValue(t.Columns[k.Col].Name)
				}
			}
			// A partial index's predicate canonical text; NULL for a non-partial index (indexes.md §9).
			predicate := NullValue()
			if idx.Predicate != nil {
				predicate = TextValue(idx.Predicate.ExprText)
			}
			// Each key element's order flags (indexes.md §11), parallel to columns.
			desc := make([]Value, len(idx.Keys))
			nullsFirst := make([]Value, len(idx.Keys))
			for j := range idx.Keys {
				o := idx.keyOrder(j)
				desc[j] = BoolValue(o.Desc)
				nullsFirst[j] = BoolValue(o.NullsFirst)
			}
			out = append(out, storedRow{
				TextValue(idx.Name),
				TextValue(t.Name),
				ArrayValue(cols),
				BoolValue(idx.Unique),
				TextValue(indexMethodName(idx.Kind)),
				predicate,
				ArrayValue(desc),
				ArrayValue(nullsFirst),
			})
		}
	}
	return out, nil
}

func (db *engine) jedStatisticsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, item := range snap.statisticsSorted() {
		table := snap.tables[item.table]
		if table == nil || item.column >= len(table.Columns) {
			continue
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		statistics := item.statistics
		distinct := NullValue()
		if statistics.DistinctCount != nil {
			distinct = IntValue(*statistics.DistinctCount)
		}
		averageWidth := NullValue()
		nonnull := statistics.AnalyzedRows - statistics.NullCount
		if nonnull > 0 {
			averageWidth = IntValue((statistics.WidthSum + nonnull - 1) / nonnull)
		}
		termCount := NullValue()
		if statistics.Terms != nil {
			termCount = IntValue(int64(len(statistics.Terms.Entries)))
		}
		out = append(out, storedRow{
			TextValue(table.Name), TextValue(table.Columns[item.column].Name),
			IntValue(statistics.AnalyzedRows), BoolValue(statistics.Stale),
			IntValue(statistics.NullCount), distinct, IntValue(int64(statistics.SampleRows)),
			averageWidth, IntValue(int64(len(statistics.MCV))),
			IntValue(int64(len(statistics.Histogram))), termCount,
		})
	}
	return out, nil
}

// jedConstraintsRows generates the rows of the jed_constraints catalog relation (introspection.md
// §5.1): one row per CHECK / UNIQUE / FK / EXCLUDE constraint of every user table of the scope's
// snapshot, in (exact table name, then a fixed KIND order — check, unique, foreign_key,
// exclude — each already held in ascending name byte order). PRIMARY KEY / NOT NULL are
// deliberately absent (they own no named object and are described by jed_columns). A UNIQUE
// constraint IS its backing unique b-tree index (constraints.md §5), so type='unique' lists every
// unique index; expression is the persisted canonical CHECK text (constraints.md §4.5). Cost
// mirrors jedTablesRows.
func (db *engine) jedConstraintsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	textArr := func(names []string) Value {
		vals := make([]Value, len(names))
		for i, n := range names {
			vals[i] = TextValue(n)
		}
		return ArrayValue(vals)
	}
	var out []storedRow
	for _, t := range snap.tablesSorted() {
		// CHECK: name / table / 'check' / NULL columns / expression text / NULL ref_*.
		for _, ck := range t.Checks {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			out = append(out, storedRow{
				TextValue(ck.Name),
				TextValue(t.Name),
				TextValue("check"),
				NullValue(),
				TextValue(ck.ExprText),
				NullValue(),
				NullValue(),
				NullValue(),
				NullValue(),
			})
		}
		// UNIQUE: every unique b-tree index that backs a UNIQUE constraint (a bare CREATE UNIQUE
		// INDEX is an index, not a constraint).
		for _, idx := range t.Indexes {
			if !idx.isUniqueConstraint() {
				continue
			}
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			// A column key shows its column name; an expression key its canonical text.
			cols := make([]string, len(idx.Keys))
			for j, k := range idx.Keys {
				if k.Expr != nil {
					cols[j] = k.Expr.ExprText
				} else {
					cols[j] = t.Columns[k.Col].Name
				}
			}
			out = append(out, storedRow{
				TextValue(idx.Name),
				TextValue(t.Name),
				TextValue("unique"),
				textArr(cols),
				NullValue(),
				NullValue(),
				NullValue(),
				NullValue(),
				NullValue(),
			})
		}
		// FOREIGN KEY: local columns / referenced (parent) table + columns (rendered from the
		// parent's canonical names — the parent always exists, it cannot be dropped while referenced,
		// constraints.md §6.10).
		for _, fk := range t.ForeignKeys {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			local := make([]string, len(fk.Columns))
			for j, ord := range fk.Columns {
				local[j] = t.Columns[ord].Name
			}
			parent, _ := snap.table(fk.RefTable)
			refTable := fk.RefTable
			if parent != nil {
				refTable = parent.Name
			}
			refCols := make([]string, len(fk.RefColumns))
			for j, ord := range fk.RefColumns {
				if parent != nil && ord < len(parent.Columns) {
					refCols[j] = parent.Columns[ord].Name
				}
			}
			out = append(out, storedRow{
				TextValue(fk.Name),
				TextValue(t.Name),
				TextValue("foreign_key"),
				textArr(local),
				NullValue(),
				TextValue(refTable),
				textArr(refCols),
				NullValue(),
				// The match type (constraints.md §6.3): full or the default simple.
				TextValue(fkMatchType(fk.MatchFull)),
			})
		}
		// EXCLUDE: the excluded columns and their WITH operators, both in element order.
		for _, exc := range t.Exclusions {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			cols := make([]string, len(exc.Elements))
			ops := make([]string, len(exc.Elements))
			for j, el := range exc.Elements {
				cols[j] = t.Columns[el.Column].Name
				ops[j] = exclusionOpSymbol(el)
			}
			// A partial exclusion's WHERE predicate text (gist.md §7.1); NULL otherwise.
			expression := NullValue()
			for _, ix := range t.Indexes {
				if ix.Name == exc.Index && ix.Predicate != nil {
					expression = TextValue(ix.Predicate.ExprText)
				}
			}
			out = append(out, storedRow{
				TextValue(exc.Name),
				TextValue(t.Name),
				TextValue("exclude"),
				textArr(cols),
				expression,
				NullValue(),
				NullValue(),
				textArr(ops),
				NullValue(),
			})
		}
	}
	return out, nil
}

// jedSequencesRows generates the rows of the jed_sequences catalog relation (introspection.md
// §5.3): one row per sequence of the scope's snapshot, in ascending name byte order. The
// definition fields render as stored; last_value is NULL until the sequence has been read
// (!IsCalled — PG's pg_sequences rule); owned_by_table / owned_by_column render the OWNED BY link
// of a serial / IDENTITY column (the owning table's canonical name, the column's current name),
// NULL for a standalone sequence. Cost mirrors jedTablesRows.
func (db *engine) jedSequencesRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, seq := range snap.sequencesSorted() {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		lastValue := NullValue()
		if seq.IsCalled {
			lastValue = IntValue(seq.LastValue)
		}
		ownerTable, ownerColumn := NullValue(), NullValue()
		if seq.OwnedBy != nil {
			// The owner always exists: DROP TABLE auto-drops its owned sequences (sequences.md §12).
			ownerTable = TextValue(seq.OwnedBy.Table)
			if t, ok := snap.table(seq.OwnedBy.Table); ok {
				ownerTable = TextValue(t.Name)
				if int(seq.OwnedBy.Column) < len(t.Columns) {
					ownerColumn = TextValue(t.Columns[seq.OwnedBy.Column].Name)
				}
			}
		}
		out = append(out, storedRow{
			TextValue(seq.Name),
			IntValue(seq.Start),
			IntValue(seq.MinValue),
			IntValue(seq.MaxValue),
			IntValue(seq.Increment),
			BoolValue(seq.Cycle),
			IntValue(seq.Cache),
			lastValue,
			ownerTable,
			ownerColumn,
		})
	}
	return out, nil
}

// jedTypesRows generates the rows of the jed_types catalog relation (introspection.md §5.3): one
// row per user-defined type of the scope's snapshot, in ascending name byte order across kinds.
func (db *engine) jedTypesRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	names := make([]string, 0, len(snap.types)+len(snap.enums)+len(snap.domains))
	for name := range snap.types {
		names = append(names, name)
	}
	for name := range snap.enums {
		names = append(names, name)
	}
	for name := range snap.domains {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]storedRow, 0, len(names))
	for _, name := range names {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		kind := "composite"
		if snap.enums[name] != nil {
			kind = "enum"
		} else if snap.domains[name] != nil {
			kind = "domain"
		}
		out = append(out, storedRow{TextValue(name), TextValue(kind)})
	}
	return out, nil
}

// jedTypeFieldsRows generates the rows of the jed_type_fields catalog relation (introspection.md
// §5.3): one row per field of every user-defined type of the scope's snapshot, in (exact type
// name, ordinal) order — jed_columns' shape, with the same canonical type text. Cost mirrors
// jedTablesRows.
func (db *engine) jedTypeFieldsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, ct := range snap.compositeTypesSorted() {
		for i, f := range ct.Fields {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			out = append(out, storedRow{
				TextValue(ct.Name),
				TextValue(f.Name),
				IntValue(int64(i + 1)),
				TextValue(declTypeText(f.Domain, f.Type, f.Decimal, f.VarcharLen, f.Temporal)),
				BoolValue(f.NotNull),
			})
		}
	}
	return out, nil
}

// jedViewsRows generates the rows of the jed_views catalog relation (introspection.md §5.4): one row
// per view of the scope's snapshot, in ascending name byte order — the stored definition text, the
// output column names, and the check option (NONE / LOCAL / CASCADED, views.md §15.6). Cost mirrors
// jedTablesRows.
func (db *engine) jedViewsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, v := range snap.viewsSorted() {
		if v.Materialized {
			continue
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		cols := make([]Value, len(v.Columns))
		for i, c := range v.Columns {
			cols[i] = TextValue(c)
		}
		check := "NONE"
		switch v.CheckOption {
		case checkOptionLocal:
			check = "LOCAL"
		case checkOptionCascaded:
			check = "CASCADED"
		}
		out = append(out, storedRow{
			TextValue(v.Name), TextValue(v.Definition), ArrayValue(cols), TextValue(check),
			BoolValue(v.SecurityBarrier), BoolValue(v.SecurityInvoker),
		})
	}
	return out, nil
}

// jedMatviewsRows generates the rows of the jed_matviews catalog relation (introspection.md §5.5): one
// row per materialized view of the scope's snapshot, in ascending name byte order — the stored
// definition, the column names, and whether it is populated. Cost mirrors jedTablesRows.
func (db *engine) jedMatviewsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, v := range snap.viewsSorted() {
		if !v.Materialized {
			continue
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		cols := make([]Value, len(v.Columns))
		for i, c := range v.Columns {
			cols[i] = TextValue(c)
		}
		out = append(out, storedRow{TextValue(v.Name), TextValue(v.Definition), ArrayValue(cols), BoolValue(v.Populated)})
	}
	return out, nil
}

// jedFunctionsRows generates the rows of the jed_functions catalog relation (introspection.md §5.6):
// one row per function definition of the qualified database, in catalog key order (name, then the
// argument types' spellings). definition is a CREATE FUNCTION statement that recreates the
// definition (its facts are its kernel's, so it restates none).
func (db *engine) jedFunctionsRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var out []storedRow
	for _, d := range snap.functionsSorted() {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		out = append(out, storedRow{
			TextValue(d.Name), TextValue(d.arguments()), TextValue(d.returns()),
			TextValue(d.Kernel), TextValue(d.createStatement()),
		})
	}
	return out, nil
}

// textOrNull is s as a text value, NULL when empty.
func textOrNull(s string) Value {
	if s == "" {
		return NullValue()
	}
	return TextValue(s)
}

// jedDefinitionRows generates the rows of the jed_operators, jed_aggregates or jed_casts catalog
// relation (introspection.md §5.7–§5.9): one row per definition of the qualified database, in
// catalog key order, its definition column a statement that recreates it.
func (db *engine) jedDefinitionRows(sp *srfPlan, m *costMeter) ([]storedRow, error) {
	snap := db.snapForScope(sp.introspectScope)
	if snap == nil {
		return nil, newError(UndefinedTable, `database "`+sp.introspectScope+`" is not attached`)
	}
	var rows []storedRow
	switch sp.kind {
	case srfJedOperators:
		for _, d := range snap.operatorsSorted() {
			rows = append(rows, storedRow{
				TextValue(d.Name), textOrNull(d.Left), TextValue(d.Right), TextValue(d.Function),
				textOrNull(d.Commutator), textOrNull(d.Negator), TextValue(d.Restrict.class()),
				TextValue(d.createStatement()),
			})
		}
	case srfJedAggregates:
		for _, d := range snap.aggregatesSorted() {
			init := NullValue()
			if d.InitCond != nil {
				init = TextValue(*d.InitCond)
			}
			rows = append(rows, storedRow{
				TextValue(d.Name), TextValue(d.argList()), textOrNull(d.SFunc),
				textOrNull(d.SType), textOrNull(d.FinalFunc), init, textOrNull(d.Kernel), TextValue(d.createStatement()),
			})
		}
	case srfJedCasts:
		for _, d := range snap.castsSorted() {
			rows = append(rows, storedRow{
				TextValue(d.Source), TextValue(d.Target), TextValue(d.Function),
				TextValue(d.contextWord()), TextValue(d.createStatement()),
			})
		}
	}
	for range rows {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
	}
	return rows, nil
}

// generateSeriesRows generates the rows of a generate_series(start, stop[, step]) FROM-clause
// source (spec/design/functions.md §10), as one-column rows. The args evaluate ONCE against the
// outer environment with no local row (non-LATERAL). PostgreSQL semantics: any NULL arg → zero
// rows; a step of zero → 22023; start > stop with a positive step (or the reverse) → zero rows;
// an i64 overflow while stepping STOPS the series cleanly (no trap). Each generated element
// charges one generated_row AT THE SOURCE, guarded so a max_cost ceiling aborts a runaway series
// (54P01) mid-generation before the whole thing materializes (CLAUDE.md §13).
func (db *engine) generateSeriesRows(sp *srfPlan, env *evalEnv, m *costMeter, mask []bool) ([]storedRow, error) {
	vals := make([]Value, 0, 3)
	for _, e := range sp.args {
		v, err := e.eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	// Any NULL argument yields zero rows (PG).
	numeric := false
	for _, v := range vals {
		switch v.kind {
		case ValNull:
			return nil, nil
		case ValDecimal:
			numeric = true
		}
	}
	if vals[0].kind == ValTimestamp || vals[0].kind == ValTimestamptz {
		return generateTimestampSeriesRows(vals, env, m, mask)
	}
	// A decimal argument means the numeric overload (the resolver typed the column decimal).
	if numeric {
		return generateNumericSeriesRows(vals, m, mask)
	}
	start, stop, step := vals[0].num, vals[1].num, int64(1)
	if len(vals) == 3 {
		step = vals[2].num
	}
	if step == 0 {
		return nil, newError(InvalidParameterValue, "step size cannot be equal to zero")
	}
	var out []storedRow
	cur := start
	for {
		inRange := false
		if step > 0 {
			inRange = cur <= stop
		} else {
			inRange = cur >= stop
		}
		if !inRange {
			break
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		row := storedRow{IntValue(cur)}
		if err := m.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
			return nil, err
		}
		out = append(out, row)
		// i64 overflow while stepping ends the series cleanly, matching PostgreSQL.
		next := cur + step
		if (step > 0 && next < cur) || (step < 0 && next > cur) {
			break
		}
		cur = next
	}
	return out, nil
}

// generateTimestampSeriesRows is generate_series over timestamp or timestamptz (functions.md §10); the
// values are non-NULL. Each element after the first is the previous plus the step by the operator
// timestamp[tz] + interval — a timestamptz on the calendar of the session zone, or of the zone
// argument — so its 22008 past the type's range ends the statement, and a timestamptz step charges the
// operator's timezone units. A zero step is 22023; its sign, by interval comparison, is the direction.
// Each element charges one generated_row.
func generateTimestampSeriesRows(vals []Value, env *evalEnv, m *costMeter, mask []bool) ([]storedRow, error) {
	zoned, zone := vals[0].kind == ValTimestamptz, env.exec.session.timeZone
	if len(vals) == 4 {
		var ok bool
		if zone, ok = env.exec.session.env.resolveZone(vals[3].str()); !ok {
			return nil, newError(InvalidParameterValue, fmt.Sprintf("time zone \"%s\" not recognized", vals[3].str()))
		}
	}
	cur, stop, step := vals[0].num, vals[1].num, vals[2].interval()
	sign := step.spanCmp(Interval{})
	if sign == 0 {
		return nil, newError(InvalidParameterValue, "step size cannot equal zero")
	}
	var out []storedRow
	for (sign > 0 && cur <= stop) || (sign < 0 && cur >= stop) {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		row := storedRow{TimestampValue(cur)}
		if zoned {
			row[0] = TimestamptzValue(cur)
		}
		if err := m.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
			return nil, err
		}
		out = append(out, row)
		var err error
		if zoned {
			if n := tsShiftZoneConsults(cur, step); n != 0 {
				m.Charge(n * costs.Timezone)
				if err := m.Guard(); err != nil {
					return nil, err
				}
			}
			cur, err = tsShiftZoned(cur, step, false, zone)
		} else {
			cur, err = tsShift(cur, step, false)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// generateNumericSeriesRows is the numeric overload of generate_series (spec/design/functions.md
// §10): every argument promotes to decimal (the values are non-NULL). The first element is start at
// its own scale; each later one is the previous plus step (decimal add, scale max(s1, s2)), so
// generate_series(3, 1, -0.75) yields 3, 2.25, 1.50 as in PostgreSQL. A zero step is 22023. Each
// element charges one generated_row; the bound compare and the step add each charge
// decimal_work × (W − 1) (cost.md §3). An add over the decimal cap ends the series cleanly: the
// value would already lie past stop.
func generateNumericSeriesRows(vals []Value, m *costMeter, mask []bool) ([]storedRow, error) {
	dec := func(v Value) Decimal {
		if v.kind == ValDecimal {
			return *v.decimal()
		}
		return decimalFromInt64(v.num)
	}
	start, stop, step := dec(vals[0]), dec(vals[1]), decimalFromInt64(1)
	if len(vals) == 3 {
		step = dec(vals[2])
	}
	if step.IsZero() {
		return nil, newError(InvalidParameterValue, "step size cannot equal zero")
	}
	up := !step.neg
	var out []storedRow
	cur := start
	for {
		m.Charge(costs.DecimalWork * (workLinear(cur, stop) - 1))
		if err := m.Step(); err != nil {
			return nil, err
		}
		ord := cur.Cmp(stop)
		if (up && ord > 0) || (!up && ord < 0) {
			break
		}
		m.Charge(costs.GeneratedRow)
		row := storedRow{DecimalValue(cur)}
		if err := m.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
			return nil, err
		}
		out = append(out, row)
		m.Charge(costs.DecimalWork * (workLinear(cur, step) - 1))
		next, err := cur.add(step)
		if err != nil {
			break
		}
		cur = next
	}
	return out, nil
}

// jsonSrfRows generates the rows of a json/jsonb single-column SRF (B2, json-sql-functions.md §3). A
// NULL argument yields zero rows (empty_on_null). array_elements[_text] over a non-array, or
// object_keys over a non-object, is 22023. Each produced row charges one generated_row.
func (db *engine) jsonSrfRows(sp *srfPlan, env *evalEnv, m *costMeter) ([]storedRow, error) {
	arg, err := sp.args[0].eval(nil, env, m)
	if err != nil {
		return nil, err
	}
	// json[b]_populate_record(set) (R2) carries its base row as the second arg: a NULL base is an
	// all-NULL row of the composite's shape. The `_to_record` forms have no base (nil).
	var base storedRow
	if (sp.kind == srfJSONRecord || sp.kind == srfJSONRecordset) && len(sp.args) == 2 {
		bv, err := sp.args[1].eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		if bv.kind != ValNull {
			base = *bv.composite()
		}
	}
	if arg.kind == ValNull {
		// A NULL document: populate_record returns the base row unchanged (PostgreSQL returns the
		// record argument as is — one row, all NULL for a NULL base); every other form yields no rows.
		if sp.kind == srfJSONRecord && len(sp.args) == 2 {
			if base == nil {
				base = make(storedRow, len(sp.recordCols))
				for i := range base {
					base[i] = NullValue()
				}
			}
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			return []storedRow{base}, nil
		}
		return nil, nil
	}
	// The json array_elements / each variants walk the verbatim text (json.md §4) instead of a parsed
	// node tree, returning each element / member value as its exact sub-text.
	switch sp.kind {
	case srfJsonArrayElements, srfJsonArrayElementsText, srfJsonEach, srfJsonEachText:
		return jsonVerbatimSrfRows(sp.kind, arg.str(), m)
	}
	// A json argument is de-escaped (PG lexes it with need_escapes), but PG raises a root
	// container's kind error at its opening bracket, before lexing inside it (json.md §4.2).
	var node JSONNode
	switch {
	case arg.kind == ValJSON && (sp.kind == srfJsonObjectKeys || sp.kind == srfJSONRecord):
		node, err = parsePreservingJSONUnlessRoot(arg.str(), '[')
	case arg.kind == ValJSON && sp.kind == srfJSONRecordset:
		text := arg.str()
		if start := skipJSONWS(text, 0); start < len(text) && text[start] == '[' {
			return jsonRecordsetRowsVerbatim(sp, text, base, env, m)
		}
		node, err = parsePreservingJSONUnlessRoot(text, '{')
	default:
		node, err = jsonArgNode(arg)
	}
	if err != nil {
		return nil, err
	}
	var out []storedRow
	switch sp.kind {
	case srfJsonbArrayElements, srfJsonbArrayElementsText:
		if node.Kind != JArray {
			return nil, newError(InvalidParameterValue, "cannot extract elements from a scalar")
		}
		for i := range node.Arr {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			e := node.Arr[i]
			var v Value
			if sp.kind == srfJsonbArrayElementsText {
				if s, ok := jsonNodeToText(&e); ok {
					v = TextValue(s)
				} else {
					v = NullValue()
				}
				// A container element's render is a growth kernel (cost.md §8.1, S5).
				if jsonIsContainer(&e) && !rexprIsConstant(sp.args[0]) {
					if err := chargeOutput(m, v); err != nil {
						return nil, err
					}
				}
			} else {
				v = JSONBValue(e)
			}
			out = append(out, storedRow{v})
		}
	case srfJsonbObjectKeys, srfJsonObjectKeys:
		if node.Kind != JObject {
			return nil, newError(InvalidParameterValue, "cannot call jsonb_object_keys on a non-object")
		}
		for i := range node.Obj {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			out = append(out, storedRow{TextValue(node.Obj[i].Key)})
		}
	case srfJsonbEach, srfJsonbEachText:
		if node.Kind != JObject {
			return nil, newError(InvalidParameterValue, "cannot call "+srfKindName(sp.kind)+" on a non-object")
		}
		for i := range node.Obj {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			// (key text, value): jsonb_each keeps the value node; _text renders ->>-style
			// (a string member's raw content, a JSON null → SQL NULL, else canonical).
			var value Value
			if sp.kind == srfJsonbEachText {
				if s, ok := jsonNodeToText(&node.Obj[i].Val); ok {
					value = TextValue(s)
				} else {
					value = NullValue()
				}
				// A container member's render is a growth kernel (cost.md §8.1, S5).
				if jsonIsContainer(&node.Obj[i].Val) && !rexprIsConstant(sp.args[0]) {
					if err := chargeOutput(m, value); err != nil {
						return nil, err
					}
				}
			} else {
				value = JSONBValue(node.Obj[i].Val)
			}
			out = append(out, storedRow{TextValue(node.Obj[i].Key), value})
		}
	case srfJSONRecord:
		// json[b]_to_record (R1): one record row, mapping members → the col-def columns by name.
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		// A json document's members convert from their source text (json-table.md §2).
		verbatim := ""
		if arg.kind == ValJSON {
			verbatim = arg.str()
		}
		row, err := jsonRecordRow(&node, verbatim, sp.recordCols, base, env, m)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	case srfJSONRecordset:
		// json[b]_to_recordset (R1): one record row per element of a top-level array (preserving
		// order); a non-array document → 22023.
		if node.Kind != JArray {
			return nil, newError(InvalidParameterValue, "cannot call json_to_recordset on a non-array")
		}
		for i := range node.Arr {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			row, err := jsonRecordRow(&node.Arr[i], "", sp.recordCols, base, env, m)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	case srfJsonbPathQuery:
		// jsonb_path_query (P2, jsonpath.md §5.2): one jsonb row per path-evaluation-sequence item.
		// The context node is already parsed above (`node`). STRICT: a NULL path, vars, or silent →
		// zero rows. The vars object is checked before evaluation; silent mode returns the items found
		// before a SQL/JSON error (jsonpath.md §5). The resolver restricts the path argument to
		// jsonpath (its canonical text in Str).
		path, err := sp.args[1].eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		varsV, err := sp.args[2].eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		silentV, err := sp.args[3].eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		if path.kind == ValNull || varsV.kind == ValNull || silentV.kind == ValNull {
			return nil, nil
		}
		varsNode := varsV.jsonb()
		if err := checkVarsObject(varsNode); err != nil {
			return nil, err
		}
		compiled, err := compileMetered(path.str(), m, db.session.env.propertyTable())
		if err != nil {
			return nil, err
		}
		opts := jpEvalOpts{vars: jpObjectVars(varsNode)}
		var seq []JSONNode
		if silentV.boolVal() {
			seq, _, err = compiled.EvalSilent(node, opts, m)
		} else {
			seq, err = compiled.Eval(node, opts, m)
		}
		if err != nil {
			return nil, err
		}
		for i := range seq {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			out = append(out, storedRow{JSONBValue(seq[i])})
		}
	default:
		panic("jsonSrfRows only handles the json SRF kinds")
	}
	return out, nil
}

// jsonRecordRow builds one output row for json[b]_to_record(set) (R1) and json[b]_populate_record(set)
// (R2): map each declared column to the JSON object's member of that name, coercing it to the column
// type. A JSON null member → SQL NULL; a missing member → the base row's field (`base`, the populate
// forms) or SQL NULL (`base` nil, the `_to_record` forms); a non-object node → 22023. A `json`
// document keeps duplicate keys, and the LAST one wins, as PostgreSQL's hash of the object does
// (json-table.md §2). The base row is never modified.
//
// verbatim is the object's own text when the document is `json` ("" for jsonb): each member then
// converts from its source text, as PostgreSQL's json populate path does (json-table.md §2): a string
// member de-escaped, any other member its exact sub-text (a container keeps its whitespace and key
// order, a number its spelling).
func jsonRecordRow(node *JSONNode, verbatim string, cols []catColumn, base storedRow, env *evalEnv, m *costMeter) (storedRow, error) {
	if node.Kind != JObject {
		return nil, newError(InvalidParameterValue, "argument of json_to_record must be a JSON object")
	}
	if verbatim != "" {
		return jsonRecordRowVerbatim(verbatim, cols, base, env, m)
	}
	row := make(storedRow, 0, len(cols))
	for ci := range cols {
		col := &cols[ci]
		var member *JSONNode
		for mi := range node.Obj {
			if node.Obj[mi].Key == col.Name {
				member = &node.Obj[mi].Val // last wins
			}
		}
		if member == nil && base != nil {
			row = append(row, base[ci])
			continue
		}
		v := NullValue()
		if member != nil && member.Kind != JNull {
			var err error
			v, err = coerceJSONMember(member, col.Type, columnTypmod(col), col.Name, env, m)
			if err != nil {
				return nil, err
			}
		}
		if col.Domain != nil {
			if err := env.exec.enforceColumnDomain(col, v, env.rng, m); err != nil {
				return nil, err
			}
		}
		row = append(row, v)
	}
	return row, nil
}

// jsonRecordRowVerbatim is jsonRecordRow over a `json` object's text: each declared column takes the
// last member of its name, converted from that member's source sub-text (coerceJSONMemberVerbatim).
func jsonRecordRowVerbatim(text string, cols []catColumn, base storedRow, env *evalEnv, m *costMeter) (storedRow, error) {
	members, err := verbatimObjectMembers(text)
	if err != nil {
		return nil, err
	}
	row := make(storedRow, 0, len(cols))
	for ci := range cols {
		col := &cols[ci]
		sub, found := "", false
		for _, mem := range members {
			if mem.key == col.Name {
				sub, found = mem.value, true // last wins
			}
		}
		if !found && base != nil {
			row = append(row, base[ci])
			continue
		}
		v := NullValue()
		if found {
			v, err = coerceJSONMemberVerbatim(sub, col.Type, columnTypmod(col), col.Name, env, m)
			if err != nil {
				return nil, err
			}
		}
		if col.Domain != nil {
			if err := env.exec.enforceColumnDomain(col, v, env.rng, m); err != nil {
				return nil, err
			}
		}
		row = append(row, v)
	}
	return row, nil
}

// coerceJSONMemberVerbatim coerces a `json` document's member to a record column's type from its
// source sub-text (json-table.md §2, PostgreSQL's populate_scalar over json): a JSON null → SQL NULL;
// a `jsonb` column parses the sub-text; a `json` column takes it verbatim, except that a string member
// is re-quoted from its de-escaped content; every other scalar coerces the `->>`-style text (a string
// de-escaped, anything else the sub-text) through the cast machinery.
func coerceJSONMemberVerbatim(sub string, colTy dataType, tm typmod, colName string, env *evalEnv, m *costMeter) (Value, error) {
	text, ok, err := verbatimToText(sub)
	if err != nil {
		return Value{}, err
	}
	if !ok {
		return NullValue(), nil
	}
	if _, ok := colTy.AsScalar(); !ok && !colTy.Host.preloaded() {
		// A preloaded type (uuid) coerces by its scalar, as before it was a host type.
		return Value{}, newError(FeatureNotSupported, "a composite/array record column is not supported yet")
	}
	switch {
	case colTy.IsJsonb():
		node, err := jsonbIn(sub)
		if err != nil {
			return Value{}, err
		}
		return JSONBValue(node), nil
	case colTy.IsJson():
		if sub[0] == '"' {
			node := JSONNode{Kind: JString, S: text}
			return JSONValue(jsonbOut(&node)), nil
		}
		return JSONValue(sub), nil
	default:
		return readJSONMemberText(text, colTy, tm, colName, env, m)
	}
}

// readJSONMemberText reads a member's text as a value of the record column colName's type, under the
// column's typmod as a stored value takes it (json-table.md §2): a string too long for varchar(n) or
// char(n) is 22001 unless the excess is spaces, never cut as an explicit cast cuts it.
func readJSONMemberText(text string, colTy dataType, tm typmod, colName string, env *evalEnv, m *costMeter) (Value, error) {
	if h := scalarlessEntry(colTy); h != nil {
		// Read under the column's typmod (an interval's qualifier, interval.md §6.1).
		return h.readUnderTypmod(text, tm, env.exec.inputZone())
	}
	st := colTy.ScalarTy()
	if st.IsText() || st.IsBpchar() {
		return storeValue(TextValue(text), st, tm, false, colName, env.exec.inputZone())
	}
	rexpr, _, err := coerceStringLiteral(text, st, tm, env.exec.inputZone())
	if err != nil {
		return Value{}, err
	}
	return rexpr.eval(nil, env, m)
}

// scalarlessEntry is the entry of a scalarless built-in type t (uuid), which reads a text by its
// input (builtin-registration.md §3.6 item 5); nil for any other type.
func scalarlessEntry(t dataType) *hostTypeEntry {
	if h := t.hostEntry(); h != nil && h.preloaded() && h.scalar == scalarNone {
		return h
	}
	return nil
}

// coerceJSONMember coerces a JSON member node to a record column's type (R1, the JSON_VALUE scalar
// path): a `jsonb` column embeds the node, a `json` column its canonical text, every other scalar
// coerces the node's `->>`-style text through the cast machinery (so `"42"` / `42` → an `int`
// column, etc.). A composite/array column type is a deferred 0A000.
func coerceJSONMember(node *JSONNode, colTy dataType, tm typmod, colName string, env *evalEnv, m *costMeter) (Value, error) {
	// A composite / array / range field type is a deferred 0A000 (only scalar / json / jsonb coerce
	// this slice). R1's col-def list rejects these at resolve; R2's composite fields can carry one.
	if _, ok := colTy.AsScalar(); !ok && !colTy.Host.preloaded() {
		// A preloaded type (uuid) coerces by its scalar, as before it was a host type.
		return Value{}, newError(FeatureNotSupported, "a composite/array record column is not supported yet")
	}
	switch {
	case colTy.IsJsonb():
		return JSONBValue(*node), nil
	case colTy.IsJson():
		return JSONValue(jsonbOut(node)), nil
	default:
		text, ok := jsonNodeToText(node)
		if !ok {
			return NullValue(), nil
		}
		return readJSONMemberText(text, colTy, tm, colName, env, m)
	}
}

// isSQLJSONError reports whether an error is a SQL/JSON error caught by a query function's `ON ERROR`
// clause: a data exception (class `22`). Resource / cost aborts (class `53`/`54`) propagate
// unconditionally.
func isSQLJSONError(err error) bool {
	if ee, ok := err.(*EngineError); ok {
		return strings.HasPrefix(ee.Code(), "22")
	}
	return false
}

// jsonDefaults are the `DEFAULT expr` expressions of a SQL/JSON query function's ON EMPTY / ON ERROR
// clauses and the row they are evaluated against (json-sql-functions.md §5.3).
type jsonDefaults struct {
	onEmpty *rExpr
	onError *rExpr
	row     storedRow
}

// jsonClause names which clause a behavior answers: ON EMPTY or ON ERROR (named in a DEFAULT
// coercion error).
type jsonClause int

const (
	jsonClauseEmpty jsonClause = iota
	jsonClauseError
)

// applyJSONBehavior applies an `ON ERROR` / `ON EMPTY` behavior → a value of the RETURNING type.
// underlying is the SQL/JSON error this behavior replaces (raised verbatim by `ERROR`). A `DEFAULT
// expr` is evaluated here, outside the clause: its own errors propagate, as in PostgreSQL. Its value
// is already of the RETURNING type, except a jsonb value, which is coerced as a JSON item
// (PostgreSQL's runtime json_populate_type coercion); a failure there is 42804.
func applyJSONBehavior(behavior jsonOnBehavior, clause jsonClause, defaults jsonDefaults, underlying error, returning dataType, env *evalEnv, m *costMeter) (Value, error) {
	switch behavior {
	case jOBDefault:
		expr, name := defaults.onEmpty, "EMPTY"
		if clause == jsonClauseError {
			expr, name = defaults.onError, "ERROR"
		}
		v, err := expr.eval(defaults.row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind != ValJSONB || returning.IsJsonb() {
			return v, nil
		}
		out, err := coerceJSONMember(v.jsonb(), returning, typmod{}, "", env, m)
		if err != nil {
			var ee *EngineError
			if !isSQLJSONError(err) || !errors.As(err, &ee) {
				return Value{}, err
			}
			return Value{}, newError(DatatypeMismatch, "could not coerce ON "+name+" expression (DEFAULT) to the RETURNING type").withDetail(ee.Message)
		}
		return out, nil
	case jOBError:
		return Value{}, underlying
	case jOBNull:
		return NullValue(), nil
	case jOBTrue:
		return BoolValue(true), nil
	case jOBFalse:
		return BoolValue(false), nil
	case jOBUnknown:
		return NullValue(), nil
	case jOBEmptyArray:
		return jsonNodeAsReturning(JSONNode{Kind: JArray}, returning, env, m)
	default: // JOBEmptyObject
		return jsonNodeAsReturning(JSONNode{Kind: JObject}, returning, env, m)
	}
}

// jsonNodeAsReturning renders a json result node as the RETURNING type: `jsonb` embeds, `json` its
// canonical text, any other scalar coerces the node's `->>`-style text through the cast machinery.
func jsonNodeAsReturning(node JSONNode, returning dataType, env *evalEnv, m *costMeter) (Value, error) {
	return coerceJSONMember(&node, returning, typmod{}, "", env, m)
}

// evalJSONSqlResult applies the SQL/JSON query-function semantics (JSON_VALUE / JSON_QUERY) to an
// evaluated sequence. (JSON_EXISTS is handled inline — non-empty → true.)
// constant reports that the context and path are both constant operands, so a wrapped JSON_QUERY
// result is free like any constant growth kernel (cost.md §8.1).
func evalJSONSqlResult(kind jsonSqlKind, seq []JSONNode, returning dataType, wrapper jsonWrapper, onEmpty, onError jsonOnBehavior, defaults jsonDefaults, constant bool, env *evalEnv, m *costMeter) (Value, error) {
	switch kind {
	case jsExists:
		return BoolValue(len(seq) > 0), nil
	case jsValue:
		if len(seq) == 0 {
			return applyJSONBehavior(onEmpty, jsonClauseEmpty, defaults, newError(NoSQLJSONItem, "no SQL/JSON item"), returning, env, m)
		}
		if len(seq) > 1 {
			return applyJSONBehavior(onError, jsonClauseError, defaults,
				newError(MoreThanOneSQLJSONItem, "JSON path expression in JSON_VALUE should return singleton scalar item"),
				returning, env, m)
		}
		item := seq[0]
		// JSON_VALUE requires a SCALAR item (PG 2203F otherwise).
		if item.Kind == JArray || item.Kind == JObject {
			return applyJSONBehavior(onError, jsonClauseError, defaults,
				newError(SQLJSONScalarRequired, "JSON path expression in JSON_VALUE should return singleton scalar item"),
				returning, env, m)
		}
		// Coerce the scalar to the RETURNING type (a JSON null → SQL NULL). A coercion failure is a
		// SQL/JSON error honored by ON ERROR.
		v, err := coerceJSONMember(&item, returning, typmod{}, "", env, m)
		if err != nil {
			if isSQLJSONError(err) {
				return applyJSONBehavior(onError, jsonClauseError, defaults, err, returning, env, m)
			}
			return Value{}, err
		}
		return v, nil
	default: // jsQuery
		// Whether a wrapper built an array: then JSON_QUERY is a growth kernel (cost.md §8.1).
		wrapped := wrapper == jWUnconditional || (wrapper == jWConditional && len(seq) != 1)
		var node JSONNode
		switch wrapper {
		case jWUnconditional:
			node = JSONNode{Kind: JArray, Arr: seq}
		case jWConditional:
			if len(seq) == 1 {
				node = seq[0]
			} else {
				node = JSONNode{Kind: JArray, Arr: seq}
			}
		default: // JWWithout
			if len(seq) == 0 {
				return applyJSONBehavior(onEmpty, jsonClauseEmpty, defaults, newError(NoSQLJSONItem, "no SQL/JSON item"), returning, env, m)
			}
			if len(seq) > 1 {
				return applyJSONBehavior(onError, jsonClauseError, defaults,
					newError(MoreThanOneSQLJSONItem, "JSON path expression in JSON_QUERY should return singleton item without wrapper"),
					returning, env, m)
			}
			node = seq[0]
		}
		// A wrapper nests the items one level (json.md §6.4) — not a SQL/JSON error, so it is raised
		// regardless of ON ERROR.
		if err := checkJSONDepth(&node); err != nil {
			return Value{}, err
		}
		out, err := jsonNodeAsReturning(node, returning, env, m)
		if err != nil {
			return Value{}, err
		}
		if wrapped && !constant {
			if err := chargeOutput(m, out); err != nil {
				return Value{}, err
			}
		}
		return out, nil
	}
}

// ----------------------------------------------------------------------------------------------
// JSON_TABLE (T1, json-table.md §3)
// ----------------------------------------------------------------------------------------------

// jtAssign is a sparse assignment of a JSON_TABLE row — `(flat column index, value)` pairs;
// unassigned columns are NULL (the LEFT-OUTER / sibling-UNION fill).
type jtAssign struct {
	idx int
	v   Value
}

// jsonTableRows generates the rows of a JSON_TABLE SRF (T1, json-table.md §3) — the default-plan
// recursive expansion (parent→child LEFT OUTER, sibling NESTED paths UNIONed). A NULL ctx → zero
// rows; a structural error evaluating the root path → zero rows.
func (db *engine) jsonTableRows(sp *srfPlan, env *evalEnv, m *costMeter) ([]storedRow, error) {
	plan := sp.jsonTable
	// The PASSING values are evaluated first, as PostgreSQL's JSON_TABLE does (even for a NULL
	// context).
	bindings, err := passingBindings(sp.args[1:], plan.passingNames, nil, env, m)
	if err != nil {
		return nil, err
	}
	vars := jpPassingVarsOf(bindings, int64(len(plan.passingNames)))
	ctx, err := sp.args[0].eval(nil, env, m)
	if err != nil {
		return nil, err
	}
	if ctx.kind == ValNull {
		return nil, nil
	}
	// A json context is converted to jsonb, as PostgreSQL casts it (jsonpath.md §5).
	node, err := jsonpathContextNode(ctx)
	if err != nil {
		return nil, err
	}
	// The root path → the sequence of row items (a structural error here yields no rows).
	root, err := compileMetered(plan.rootPath, m, db.session.env.propertyTable())
	if err != nil {
		return nil, err
	}
	// A navigation error yields no rows; a cost abort or a missing variable propagates (jsonpath.md
	// §7).
	items, err := root.Eval(node, jtEvalOpts(vars), m)
	if err != nil {
		if isSQLJSONError(err) {
			return nil, nil
		}
		return nil, err
	}
	// Expand the column tree over the root sequence → sparse rows, then materialize.
	sparse, err := expandJtLevel(plan.columns, items, vars, env, m)
	if err != nil {
		return nil, err
	}
	out := make([]storedRow, 0, len(sparse))
	for _, assignment := range sparse {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		row := make(storedRow, plan.width)
		for i := range row {
			row[i] = NullValue()
		}
		for _, a := range assignment {
			row[a.idx] = a.v
		}
		out = append(out, row)
	}
	return out, nil
}

// jtColumn builds a synthetic JSON_TABLE output column.
func newJtColumn(name string, ty dataType, decimal *decimalTypmod) catColumn {
	return catColumn{Name: name, Type: ty, Decimal: decimal}
}

// jtBehavior resolves an optional ON EMPTY / ON ERROR behavior to its value, falling back to def.
func jtBehavior(b *jsonOnBehavior, def jsonOnBehavior) jsonOnBehavior {
	if b != nil {
		return *b
	}
	return def
}

// checkJtDuplicateNames walks a JSON_TABLE COLUMNS tree (every nesting level shares one namespace,
// as in PostgreSQL) and reports the first column name seen twice as 42712 (json-table.md §3.1).
func checkJtDuplicateNames(cols []jtColumn, seen map[string]bool) error {
	for _, col := range cols {
		var name string
		switch c := col.(type) {
		case *jtColumnOrdinality:
			name = c.Name
		case *jtColumnRegular:
			name = c.Name
		case *jtColumnExists:
			name = c.Name
		case *jtColumnNested:
			if err := checkJtDuplicateNames(c.Columns, seen); err != nil {
				return err
			}
			continue
		}
		if seen[name] {
			return newError(DuplicateAlias, "duplicate JSON_TABLE column or path name: "+name)
		}
		seen[name] = true
	}
	return nil
}

func (db *engine) jtScalarColumn(name, typeName string, array bool) (catColumn, error) {
	if array {
		return catColumn{}, newError(FeatureNotSupported, "an array JSON_TABLE column is not supported yet")
	}
	if col, err := db.domainRecordColumn(name, typeName, nil, true); err != nil {
		return catColumn{}, err
	} else if col != nil {
		return *col, nil
	}
	if bt, ok := builtinTypeNamed(typeName); ok {
		return newJtColumn(name, bt, nil), nil
	}
	if db.compositeType(typeName) != nil || db.readSnap().enumType(typeName) != nil {
		return catColumn{}, newError(FeatureNotSupported, "a composite or enum JSON_TABLE column is not supported yet")
	}
	return catColumn{}, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", typeName))
}

// jtCompilePath compiles a JSON_TABLE column path — the explicit `PATH p`, or the default
// `$."<column_name>"` — to its canonical rendered form (validating; malformed → 42601). The default
// member name is a QUOTED jsonpath string (JSON-escaped), as PostgreSQL builds it, so a column named
// `a.b`, `a b`, or `1` reads the member of exactly that name (json-table.md §3.1).
func jtCompilePath(path *string, name string, prop *propertyTable) (string, error) {
	var src string
	if path != nil {
		src = *path
	} else {
		var b strings.Builder
		b.WriteString("$.")
		writeJSONString(name, &b)
		src = b.String()
	}
	compiled, err := compile(src, prop)
	if err != nil {
		return "", err
	}
	return compiled.Render(), nil
}

// jtEvalOpts is how JSON_TABLE evaluates its row, NESTED, and value-column paths: the full sequence,
// with its PASSING variables (jsonpath.md §3.1, §5).
func jtEvalOpts(vars jpVars) jpEvalOpts { return jpEvalOpts{vars: vars} }

// expandJtLevel expands a JSON_TABLE COLUMNS level over a sequence of row items → the sparse rows
// (the parent→child LEFT OUTER product with sibling NESTED paths UNIONed, json-table.md §3.3). Every
// path reads the PASSING variables vars.
func expandJtLevel(cols []jtCol, items []JSONNode, vars jpVars, env *evalEnv, m *costMeter) ([][]jtAssign, error) {
	var rows [][]jtAssign
	for i := range items {
		if err := m.Step(); err != nil {
			return nil, err
		}
		ord := int64(i + 1)
		item := &items[i]
		// This level's non-nested columns (regular / exists / ordinality).
		var local []jtAssign
		for _, col := range cols {
			switch c := col.(type) {
			case *jtColOrdinality:
				local = append(local, jtAssign{idx: c.idx, v: IntValue(ord)})
			case *jtColRegular:
				v, err := evalJtRegular(item, c, vars, env, m)
				if err != nil {
					return nil, err
				}
				local = append(local, jtAssign{idx: c.idx, v: v})
			case *jtColExists:
				v, err := evalJtExists(item, c, vars, env, m)
				if err != nil {
					return nil, err
				}
				local = append(local, jtAssign{idx: c.idx, v: v})
			case *jtColNested:
				// handled below
			}
		}
		// The NESTED siblings, expanded over this item (UNIONed + LEFT OUTER fill).
		var nested []*jtColNested
		for _, col := range cols {
			if n, ok := col.(*jtColNested); ok {
				nested = append(nested, n)
			}
		}
		nestedRows, err := expandJtNested(nested, item, vars, env, m)
		if err != nil {
			return nil, err
		}
		for _, nr := range nestedRows {
			row := make([]jtAssign, 0, len(local)+len(nr))
			row = append(row, local...)
			row = append(row, nr...)
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// expandJtNested expands the NESTED siblings of a level over one parent item — the default-plan
// UNION of the siblings (each row fills only its own subtree), with the parent→child LEFT OUTER fill
// (no child rows at all → one all-NULL nested row).
func expandJtNested(children []*jtColNested, item *JSONNode, vars jpVars, env *evalEnv, m *costMeter) ([][]jtAssign, error) {
	if len(children) == 0 {
		return [][]jtAssign{nil}, nil
	}
	var union [][]jtAssign
	for _, child := range children {
		p, err := compileMetered(child.path, m, env.exec.session.env.propertyTable())
		if err != nil {
			return nil, err
		}
		childSeq, err := p.Eval(*item, jtEvalOpts(vars), m)
		if err != nil {
			if isSQLJSONError(err) {
				childSeq = nil
			} else {
				return nil, err
			}
		}
		rows, err := expandJtLevel(child.columns, childSeq, vars, env, m)
		if err != nil {
			return nil, err
		}
		union = append(union, rows...)
	}
	if len(union) == 0 {
		union = append(union, nil)
	}
	return union, nil
}

// A domain's input error takes ON ERROR. A failing fallback is a RETURNING type
// mismatch (42804), and a resource abort is never a SQL/JSON error.
func jtAssignmentError(err error) bool {
	var ee *EngineError
	return isSQLJSONError(err) || (errors.As(err, &ee) && (ee.Code() == "23502" || ee.Code() == "23514"))
}

func jtDomainBehavior(c *catColumn, behavior jsonOnBehavior, clause jsonClause, defaults jsonDefaults, cause error, env *evalEnv, m *costMeter) (Value, error) {
	v, err := applyJSONBehavior(behavior, clause, defaults, cause, c.Type, env, m)
	if err != nil {
		return Value{}, err
	}
	if c.Type.IsInteger() && v.kind == ValBool {
		if v.boolVal() {
			v = IntValue(1)
		} else {
			v = IntValue(0)
		}
	}
	v, err = env.exec.assignRecordColumn(c, v, env.rng, m)
	var ee *EngineError
	if errors.As(err, &ee) && jtAssignmentError(ee) {
		name := "ERROR"
		if clause == jsonClauseEmpty {
			name = "EMPTY"
		}
		label := [...]string{"NULL", "ERROR", "TRUE", "FALSE", "UNKNOWN", "EMPTY ARRAY", "EMPTY OBJECT", "DEFAULT"}[behavior]
		return Value{}, newError(DatatypeMismatch, "could not coerce ON "+name+" expression ("+label+") to the RETURNING type").withDetail(ee.Message)
	}
	return v, err
}

// evalJtRegular evaluates a regular JSON_TABLE column over a row item — JSON_VALUE (scalar) /
// JSON_QUERY (json/jsonb) semantics, with the column's wrapper / ON EMPTY / ON ERROR.
func evalJtRegular(item *JSONNode, c *jtColRegular, vars jpVars, env *evalEnv, m *costMeter) (Value, error) {
	defaults := jsonDefaults{onEmpty: c.onEmptyDefault, onError: c.onErrorDefault}
	p, err := compileMetered(c.path, m, env.exec.session.env.propertyTable())
	if err != nil {
		return Value{}, err
	}
	seq, err := p.Eval(*item, jtEvalOpts(vars), m)
	kind := jsValue
	if c.query {
		kind = jsQuery
	}
	if c.column.Domain != nil {
		if err == nil {
			if len(seq) == 0 && (kind == jsValue || c.wrapper == jWWithout) {
				return jtDomainBehavior(&c.column, c.onEmpty, jsonClauseEmpty, defaults, newError(NoSQLJSONItem, "no SQL/JSON item"), env, m)
			}
			var v Value
			v, err = evalJSONSqlResult(kind, seq, c.returning, c.wrapper, jOBError, jOBError, defaults, false, env, m)
			if err == nil {
				v, err = env.exec.assignRecordColumn(&c.column, v, env.rng, m)
			}
			if err == nil {
				return v, nil
			}
		}
		if !jtAssignmentError(err) {
			return Value{}, err
		}
		return jtDomainBehavior(&c.column, c.onError, jsonClauseError, defaults, err, env, m)
	}
	if err != nil {
		if isSQLJSONError(err) {
			return applyJSONBehavior(c.onError, jsonClauseError, defaults, err, c.returning, env, m)
		}
		return Value{}, err
	}
	// A JSON_TABLE row item is never a constant operand, so a wrapped column charges its array.
	return evalJSONSqlResult(kind, seq, c.returning, c.wrapper, c.onEmpty, c.onError, defaults, false, env, m)
}

// evalJtExists evaluates an EXISTS JSON_TABLE column over a row item — JSON_EXISTS, coerced to the
// column type (a NON-empty sequence is true; a structural error honors ON ERROR, default FALSE).
func evalJtExists(item *JSONNode, c *jtColExists, vars jpVars, env *evalEnv, m *costMeter) (Value, error) {
	p, err := compileMetered(c.path, m, env.exec.session.env.propertyTable())
	if err != nil {
		return Value{}, err
	}
	var exists bool
	seq, err := p.Eval(*item, jpEvalOpts{exists: true, vars: vars}, m)
	if c.column.Domain != nil {
		if err == nil {
			v := BoolValue(len(seq) > 0)
			if c.returning.IsInteger() {
				if len(seq) > 0 {
					v = IntValue(1)
				} else {
					v = IntValue(0)
				}
			} else if !c.returning.IsBool() {
				return Value{}, newError(FeatureNotSupported, "an EXISTS JSON_TABLE column must be boolean or integer this slice")
			}
			v, err = env.exec.assignRecordColumn(&c.column, v, env.rng, m)
			if err == nil {
				return v, nil
			}
		}
		if !jtAssignmentError(err) {
			return Value{}, err
		}
		return jtDomainBehavior(&c.column, c.onError, jsonClauseError, jsonDefaults{}, err, env, m)
	}
	if err != nil {
		if isSQLJSONError(err) {
			switch c.onError {
			case jOBError:
				return Value{}, err
			case jOBTrue:
				exists = true
			case jOBUnknown:
				return NullValue(), nil
			default:
				exists = false
			}
		} else {
			return Value{}, err
		}
	} else {
		exists = len(seq) > 0
	}
	// Coerce the boolean to the column type (a `boolean` column → bool; an integer column → 1/0).
	switch {
	case c.returning.IsBool():
		return BoolValue(exists), nil
	case c.returning.IsInteger():
		if exists {
			return IntValue(1), nil
		}
		return IntValue(0), nil
	default:
		return Value{}, newError(FeatureNotSupported, "an EXISTS JSON_TABLE column must be boolean or integer this slice")
	}
}

// unnestRows generates the rows of an unnest(anyarray) FROM-clause source (spec/design/array-functions.md
// §9), as one-column rows. The single array argument evaluates ONCE against the outer environment with
// no local row (non-LATERAL). PostgreSQL semantics: a NULL array yields zero rows; the empty array {}
// yields zero rows; otherwise one row per element in flattened row-major order (a multidimensional array
// flattens; a NULL element is produced as a NULL row). Each produced element charges one generated_row AT
// THE SOURCE, guarded so a max_cost ceiling aborts a runaway unnest (54P01) mid-generation, exactly like
// generate_series (CLAUDE.md §13).
// regexSrfRows generates the rows of regexp_matches / regexp_split_to_table (regex.md §8c). The single
// arg is the call node: a NULL argument makes it NULL → zero rows; otherwise it yields the per-row
// values (each match's text[], or each split piece) and each charges one generated_row, guarded.
func (db *engine) regexSrfRows(sp *srfPlan, env *evalEnv, m *costMeter) ([]storedRow, error) {
	v, err := sp.args[0].eval(nil, env, m)
	if err != nil {
		return nil, err
	}
	if v.kind == ValNull {
		return nil, nil
	}
	items := v.arrayVal().Elements
	out := make([]storedRow, 0, len(items))
	for _, item := range items {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		out = append(out, storedRow{item})
	}
	return out, nil
}

func (db *engine) unnestRows(sp *srfPlan, env *evalEnv, m *costMeter, mask []bool) ([]storedRow, error) {
	v, err := sp.args[0].eval(nil, env, m)
	if err != nil {
		return nil, err
	}
	switch v.kind {
	case ValNull:
		// A NULL array → zero rows (PG; the empty_on_null discipline).
		return nil, nil
	case ValArray:
		out := make([]storedRow, 0, len(v.arrayVal().Elements))
		for _, e := range v.arrayVal().Elements {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			row := storedRow{e}
			if err := m.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
				return nil, err
			}
			out = append(out, row)
		}
		return out, nil
	default:
		panic("the resolver restricts unnest's argument to an array")
	}
}

// unnestRecordRows generates the rows of unnest(record[]) AS u(c type, …) (composite.md §13): one row
// per array element, its fields spread over the declared columns; a NULL element is a row of NULLs
// (as in PostgreSQL); a NULL array yields no rows. A field value outside a narrower declared integer
// type is 22003. Each row charges one generated_row, like unnest.
func (db *engine) unnestRecordRows(sp *srfPlan, env *evalEnv, m *costMeter, mask []bool) ([]storedRow, error) {
	v, err := sp.args[0].eval(nil, env, m)
	if err != nil {
		return nil, err
	}
	if v.kind == ValNull {
		return nil, nil
	}
	if v.kind != ValArray {
		panic("the resolver restricts unnest's argument to an array")
	}
	width := len(sp.recordCols)
	out := make([]storedRow, 0, len(v.arrayVal().Elements))
	for _, e := range v.arrayVal().Elements {
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		var row storedRow
		if e.kind == ValComposite {
			fields := *e.composite()
			row = make(storedRow, width)
			for i, f := range fields {
				if err := checkRecordFieldValue(f, sp.recordCols[i].Type); err != nil {
					return nil, err
				}
				row[i], err = db.assignRecordColumn(&sp.recordCols[i], f, env.rng, m)
				if err != nil {
					return nil, err
				}
			}
		} else {
			row = make(storedRow, width)
			for i := range row {
				row[i] = NullValue()
			}
		}
		if err := m.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// jsonRecordsetRowsVerbatim is json_to_recordset / json_populate_recordset over a json ARRAY,
// element by element the way PostgreSQL's streaming parse meets them (json.md §4.2): each element's
// escapes are checked (a `\u0000` / unpaired surrogate raises) and its row built — so an earlier
// element's conversion error precedes a later element's escape error — while a non-object element
// raises its kind error at its opening bracket (an array, unlexed) or after its token (a scalar,
// lexed first).
func jsonRecordsetRowsVerbatim(sp *srfPlan, text string, base storedRow, env *evalEnv, m *costMeter) ([]storedRow, error) {
	elems, err := verbatimArrayElements(text, "json_to_recordset", false)
	if err != nil {
		return nil, err
	}
	var out []storedRow
	for _, sub := range elems {
		e, err := parsePreservingJSONUnlessRoot(sub, '[')
		if err != nil {
			return nil, err
		}
		if err := m.Step(); err != nil {
			return nil, err
		}
		m.Charge(costs.GeneratedRow)
		row, err := jsonRecordRow(&e, sub, sp.recordCols, base, env, m)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// jsonVerbatimSrfRows generates the rows of a verbatim-json SRF (json.md §4, json-sql-functions.md
// §3): json_array_elements → one json row per array element's exact sub-text; _text → the ->>-style
// render (a string de-escaped, a JSON null → SQL NULL, else the sub-text); json_each → (key, json
// sub-text) per top-level member in INPUT order with duplicates kept; json_each_text → (key,
// ->>-style text). Each produced row charges one generated_row, like the jsonb variants.
func jsonVerbatimSrfRows(kind srfKind, text string, m *costMeter) ([]storedRow, error) {
	render := func(sub string, asText bool) (Value, error) {
		if !asText {
			return JSONValue(sub), nil
		}
		s, ok, err := verbatimToText(sub)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return NullValue(), nil
		}
		return TextValue(s), nil
	}
	var out []storedRow
	switch kind {
	case srfJsonArrayElements, srfJsonArrayElementsText:
		asText := kind == srfJsonArrayElementsText
		fn := "json_array_elements"
		if asText {
			fn = "json_array_elements_text"
		}
		elems, err := verbatimArrayElements(text, fn, asText)
		if err != nil {
			return nil, err
		}
		for _, sub := range elems {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			v, err := render(sub, asText)
			if err != nil {
				return nil, err
			}
			out = append(out, storedRow{v})
		}
	default: // srfJsonEach, srfJsonEachText
		members, err := verbatimObjectMembers(text)
		if err != nil {
			return nil, err
		}
		for _, mem := range members {
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.GeneratedRow)
			v, err := render(mem.value, kind == srfJsonEachText)
			if err != nil {
				return nil, err
			}
			out = append(out, storedRow{TextValue(mem.key), v})
		}
	}
	return out, nil
}

// fkMatchType renders a foreign key's match type for jed_constraints.match_type
// (introspection.md §5.1, constraints.md §6.3).
func fkMatchType(matchFull bool) string {
	if matchFull {
		return "full"
	}
	return "simple"
}
