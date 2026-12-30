package jed

import (
	"fmt"
	"math"
)

// Set-returning host functions (spec/design/builtin-registration.md §3.4 item 1; extensibility.md
// §4.2.9): a host function whose kernel returns a ROW STREAM, which the executor pulls one row at a
// time — never a materialized result (CLAUDE.md §9). Such a function is a FROM-clause row source, as
// jed's built-in set-returning functions are (functions.md §10): implicitly LATERAL, with
// PostgreSQL's output column naming, an optional column-alias list, and, for a function returning
// record, a column-definition list at the call. Its output is SETOF t (one column), TABLE(name t, …)
// or record. A strict function called with a NULL argument returns no rows without a call (the
// empty_on_null discipline). Each row charges generated_row plus the function's declared cost (the
// cost of one row, as PostgreSQL's COST is for a set-returning function), and the call's declared
// row estimate (ROWS, default_srf_rows by default) is the planner's cardinality.

// HostRows is the row stream a set-returning host function's kernel returns ([HostSetKernel]). The
// engine calls Next for one row at a time, only as far as the query needs: a LIMIT, or a consumer
// that stops reading, stops the calls. Next returns the row's values, one per output column in
// order (the engine copies them, so the slice may be reused), or ok=false when the stream is done.
// ctx is the call's context, valid during the Next call. The engine calls Close exactly once when it
// is done with the stream — exhausted, stopped early, or failed — and never calls Next after it.
type HostRows interface {
	Next(ctx *HostContext) (row []Value, ok bool, err error)
	Close()
}

// HostRowsFunc adapts a function to [HostRows]: Next calls it, and Close does nothing.
type HostRowsFunc func(ctx *HostContext) ([]Value, bool, error)

// Next calls f.
func (f HostRowsFunc) Next(ctx *HostContext) ([]Value, bool, error) { return f(ctx) }

// Close does nothing.
func (f HostRowsFunc) Close() {}

// HostSetKernel starts one call of a set-returning host function: it receives the call's arguments,
// as a [HostKernel] does, and returns the stream of the call's rows. A nil stream is an empty set.
// ctx is the call's context ([HostContext]): Prepared, ArgType, ResultType and the session inputs
// read as for a scalar function, and Charge charges the statement's meter. The stream's Next receives
// a context of the same call.
type HostSetKernel func(ctx *HostContext, args []Value) (HostRows, error)

// HostColumn is one output column of a TABLE function ([NewHostTableFunction]): its name and its
// type, spelled as a host function's argument types are.
type HostColumn struct {
	Name string
	Type string
}

// NewHostSetFunction returns a set-returning host function, PostgreSQL's RETURNS SETOF resultType: a
// call is a FROM-clause row source of one column of type resultType, whose rows kernel streams. The
// column is named by the table alias, else the function name. resultType may be a polymorphic
// pseudo-type, decided by the call as for [NewHostFunction], or "record": the call then declares its
// columns with a column-definition list, FROM f(…) AS t(a int, b text), and each row holds one value
// per declared column.
//
// It starts as [NewHostFunction] does — volatile, strict, cost 1 — and with a row estimate of 1000.
// The cost is charged for every row the stream returns, besides the generated_row every set-returning
// function charges per row ([HostFunction.WithCost]). A set-returning function is called only in
// FROM: a call in an expression fails with SQLSTATE 42883, as a built-in set-returning function's
// does.
func NewHostSetFunction(name string, argTypes []string, resultType string, kernel HostSetKernel) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		setKernel:    kernel,
		rows:         defaultSRFRows,
	}
}

// NewHostTableFunction returns a set-returning host function with named output columns,
// PostgreSQL's RETURNS TABLE(name type, …): each row holds one value per column, in order. A
// one-column function's column keeps its name under a table alias, as in PostgreSQL. A column's type
// is one concrete type (no family or polymorphic pseudo-type). Duplicate or empty column names fail
// registration with SQLSTATE 42P13. Otherwise it is [NewHostSetFunction].
func NewHostTableFunction(name string, argTypes []string, columns []HostColumn, kernel HostSetKernel) *HostFunction {
	f := NewHostSetFunction(name, argTypes, "record", kernel)
	f.setColumns = append(make([]HostColumn, 0, len(columns)), columns...)
	return f
}

// newEngineKernelSetFunction is [NewHostSetFunction] whose rows the set-returning engine kernel
// named kernel produces (kernels.toml set_returning), as [NewEngineKernelFunction] is
// [NewHostFunction] naming a scalar kernel: its facts are the kernel's, checked as that
// registration's are (resolveEngineKernel). jed's own registrations only
// (registerReservedSetFunctions, builtin-registration.md §7 step 6c item 4): no set kernel is offered
// to a host yet, since the regular expression ones compile their pattern at resolve.
func newEngineKernelSetFunction(name string, argTypes []string, resultType string, kernel string) *HostFunction {
	f := NewEngineKernelFunction(name, argTypes, resultType, kernel)
	f.engineSet, f.rows = true, defaultSRFRows
	return f
}

// newEngineKernelTableFunction is [NewHostTableFunction] over a set-returning engine kernel with
// output columns (json_each's key and value), as newEngineKernelSetFunction.
func newEngineKernelTableFunction(name string, argTypes []string, columns []HostColumn, kernel string) *HostFunction {
	f := newEngineKernelSetFunction(name, argTypes, "record", kernel)
	f.setColumns = append(make([]HostColumn, 0, len(columns)), columns...)
	return f
}

// returnsSet reports a set-returning registration: a host kernel's or an engine kernel's.
func (f *HostFunction) returnsSet() bool { return f.setKernel != nil || f.engineSet }

// WithRows sets a set-returning function's row estimate, PostgreSQL's ROWS n (default 1000), and
// returns f: the number of rows the planner assumes a call returns. It must be positive (SQLSTATE
// 22023 at registration); declaring it on a function that does not return a set fails with 22023.
func (f *HostFunction) WithRows(n int64) *HostFunction {
	f.rows, f.rowsDeclared = n, true
	return f
}

// hostSetForm is the shape of a set-returning function's output.
type hostSetForm uint8

const (
	// hostSetOf is SETOF t: one column of the call's result type (the entry's result or rule).
	hostSetOf hostSetForm = iota
	// hostSetTable is TABLE(name type, …): the columns of row.
	hostSetTable
	// hostSetRecord is SETOF record: the columns a call's column-definition list declares.
	hostSetRecord
)

// hostSetInfo is a set-returning function's row producer and declared output.
type hostSetInfo struct {
	kernel HostSetKernel
	form   hostSetForm
	// rows is the declared row estimate (ROWS).
	rows int64
	// row is a TABLE function's columns as an anonymous composite (names and types in order).
	row *resolvedType
}

// setSignatureFunction is f as resolveGenericSignature reads it: a TABLE or record function has no
// one result type, so its arguments resolve against a placeholder result (resolveHostSet then
// clears it).
func setSignatureFunction(f *HostFunction) *HostFunction {
	if !f.returnsSet() || (f.setColumns == nil && f.resultName != "record") {
		return f
	}
	cp := *f
	cp.resultName = "boolean"
	return &cp
}

// resolveHostSet completes a host function's entry with its set-returning output (resolveHostFunction's
// last step): ROWS on a scalar function or below 1 is 22023, a TABLE column list 42P13 when empty or
// with an empty or repeated name, 42704 for an unknown column type and 0A000 for a column of a
// family or polymorphic type.
func (b *EnvironmentBuilder) resolveHostSet(f *HostFunction, entry *hostFuncEntry) error {
	fail := func(state SQLState, msg string) error {
		return newError(state, "host function "+f.name+": "+msg)
	}
	if !f.returnsSet() {
		if f.rowsDeclared {
			return fail(InvalidParameterValue, "ROWS is not applicable when function does not return a set")
		}
		return nil
	}
	if f.rows < 1 {
		return fail(InvalidParameterValue, "ROWS must be positive")
	}
	info := &hostSetInfo{kernel: f.setKernel, rows: f.rows}
	switch {
	case f.setColumns != nil:
		if len(f.setColumns) == 0 {
			return fail(InvalidFunctionDefinition, "a TABLE function returns at least one column")
		}
		comp := &compositeRType{}
		for i, c := range f.setColumns {
			if c.Name == "" {
				return fail(InvalidFunctionDefinition, fmt.Sprintf("TABLE column %d has no name", i+1))
			}
			for _, p := range f.setColumns[:i] {
				if p.Name == c.Name {
					return fail(InvalidFunctionDefinition, fmt.Sprintf("parameter name \"%s\" used more than once", c.Name))
				}
			}
			sl, err := b.parseHostSlot(c.Type)
			if err != nil {
				return fail(UndefinedObject, "unknown column type "+c.Type)
			}
			if sl.kind != slotExact {
				return fail(FeatureNotSupported, "a TABLE column of type "+c.Type+" is not supported: a column has one concrete type")
			}
			comp.fields = append(comp.fields, compositeRField{name: c.Name, ty: slotType(sl)})
		}
		row := resolvedType{kind: rtComposite, comp: comp}
		info.form, info.row = hostSetTable, &row
	case f.resultName == "record":
		info.form = hostSetRecord
	default:
		info.form = hostSetOf
	}
	if info.form != hostSetOf {
		// No one result type: the placeholder setSignatureFunction gave is cleared.
		entry.result = noSig
		if entry.slots != nil {
			entry.rule = hostResultRule{kind: resultFixed, fixed: hostSlot{kind: slotExact, sig: noSig}}
		}
	}
	entry.set = info
	return nil
}

// remapSetInfo is a set function's output with its host types replaced through sig (freezeHosts).
func remapSetInfo(info *hostSetInfo, sig func(hostSigType) hostSigType) *hostSetInfo {
	if info == nil || info.row == nil {
		return info
	}
	cp := *info
	comp := &compositeRType{fields: make([]compositeRField, len(info.row.comp.fields))}
	for i, f := range info.row.comp.fields {
		ty := f.ty
		comp.fields[i] = compositeRField{name: f.name, ty: *remapResolved(&ty, sig)}
	}
	cp.row = &resolvedType{kind: rtComposite, comp: comp}
	return &cp
}

// funcKind is the kind of the entry (builtin-registration.md D10).
func (f *hostFuncEntry) funcKind() funcKind {
	switch {
	case f.set != nil:
		return funcKindSetReturning
	case f.window != nil:
		return funcKindWindow
	}
	return funcKindScalar
}

// noteSetResult describes a set-returning call's row type as its result (HostContext.ResultType),
// before its prepare hook runs: a TABLE function's columns, or a record function's
// column-definition list (scope.srfRow). A SETOF t call's result is t, described already.
func noteSetResult(s *scope, r *rExpr) {
	if r == nil || r.kind != reHostFunc {
		return
	}
	fn := r.hostEntry(hostRegistryOf(s))
	if fn.set == nil {
		return
	}
	row := fn.set.row
	if fn.set.form == hostSetRecord {
		row = s.srfRow
	}
	if row == nil {
		return
	}
	info := r.hostInfo.own(fn.static)
	info.result = describeType(*row)
	r.hostInfo = info
}

// ---- resolution: a FROM-clause row source ------------------------------------------------------

// resolveHostSRF resolves a FROM-clause call of a set-returning host function or function
// definition (functions.md §10, extensibility.md §4.2.9): the call matches the set functions of its
// name as a scalar call matches the scalar ones (exact signature, argument coercion, the bare-literal
// retry, named notation and defaults), and its relation is built from the chosen function's output —
// SETOF t one column named by the alias or the function, TABLE(…) its named columns (a one-column
// TABLE's column keeps its name under an alias), record the call's column-definition list. A
// column-definition list on any other function, or none on a record function, is 42601.
func (db *engine) resolveHostSRF(name string, args []*exprNode, argNames []*string, alias *string, columnDefs []typeFieldDef, argScope *scope, ptypes *paramTypes) (*catTable, *srfPlan, error) {
	reg := db.hostRegistry()
	fc := &funcCallExpr{Name: name, Args: args, ArgNames: argNames}
	if err := checkNamedCall(fc); err != nil {
		return nil, nil, err
	}
	// A column-definition list is the record call's row type, which its context describes.
	var defCols []catColumn
	if columnDefs != nil {
		if err := checkColdefNames(columnDefs); err != nil {
			return nil, nil, err
		}
		comp := &compositeRType{}
		for _, d := range columnDefs {
			col, err := db.resolveRecordColumn(d)
			if err != nil {
				return nil, nil, err
			}
			defCols = append(defCols, col)
			comp.fields = append(comp.fields, compositeRField{name: d.Name, ty: resolvedTypeOfCol(col.Type, db.readSnap())})
		}
		argScope.srfRow = &resolvedType{kind: rtComposite, comp: comp}
	}
	m, ok, err := resolveSetCall(argScope, fc, ptypes)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		if namedCall(argNames) {
			return nil, nil, namedSetCallNoMatch(reg, fc)
		}
		return nil, nil, noFuncOverload(name)
	}
	fn, t := m.fn, m.t
	notRecord := func() error {
		return newError(SyntaxError, `a column definition list is only allowed for functions returning "record"`)
	}
	var table *catTable
	switch fn.set.form {
	case hostSetOf:
		if columnDefs != nil {
			return nil, nil, notRecord()
		}
		colTy, err := typeFromResolved(t)
		if err != nil {
			return nil, nil, err
		}
		table = db.srfTable(name, alias, colTy)
		// The column carries the call's input collation as an implicit one, as a built-in
		// set-returning function's does (collation.md §1); with no collatable argument it is a
		// catalog column's, the default, as PostgreSQL's function with no collatable input
		// (jsonb_array_elements_text).
		if t.collatable() && collatableParam(fn) {
			d, err := combineDerivPtrs(argScope, args)
			if err != nil {
				return nil, nil, err
			}
			setSyntheticCollation(&table.Columns[0], d)
		}
	case hostSetTable:
		if columnDefs != nil {
			return nil, nil, notRecord()
		}
		fields := fn.set.row.comp.fields
		sc := make([]srfCol, len(fields))
		for i, f := range fields {
			ty, err := typeFromResolved(f.ty)
			if err != nil {
				return nil, nil, err
			}
			sc[i] = srfCol{name: f.name, ty: ty}
		}
		if len(sc) == 1 {
			// PostgreSQL's one-column TABLE: an OUT parameter's name, kept under an alias, and a
			// scalar function's relation (its label is a whole-row reference to the column).
			table = &catTable{Name: name, Columns: []catColumn{{Name: sc[0].name, Type: sc[0].ty}}, ScalarFunc: true}
		} else {
			table = srfTableCols(name, alias, sc)
		}
	case hostSetRecord:
		if columnDefs == nil {
			return nil, nil, newError(SyntaxError, `a column definition list is required for functions returning "record"`)
		}
		tname := name
		if alias != nil {
			tname = *alias
		}
		table = &catTable{Name: tname, Columns: defCols}
	}
	if m.host == nil {
		// A reserved registration's row source: the engine's own producer over its arguments.
		return table, &srfPlan{kind: m.kind, args: m.args}, nil
	}
	// A host function's: its kernel's stream, each row read at the declared column types.
	var cols []resolvedType
	switch fn.set.form {
	case hostSetOf:
		cols = []resolvedType{t}
	case hostSetTable:
		for _, f := range fn.set.row.comp.fields {
			cols = append(cols, f.ty)
		}
	case hostSetRecord:
		for _, f := range argScope.srfRow.comp.fields {
			cols = append(cols, f.ty)
		}
	}
	return table, &srfPlan{kind: srfHost, args: []*rExpr{m.host}, hostCols: cols, recordCols: defCols, hostRows: fn.set.rows}, nil
}

// ---- execution: the row stream ---------------------------------------------------------------

// hostSetRun is one call of a set-returning host function: its kernel's row stream, pulled a row at
// a time under the call's context.
type hostSetRun struct {
	fn         *hostFuncEntry
	cols       []resolvedType
	recordCols []catColumn
	m          *costMeter
	ctx        HostContext
	rows       HostRows
	done       bool
}

// openHostSet starts a set-returning call (sp's call node): the statement's cancellation is checked,
// the arguments evaluated, and a strict function given a NULL argument yields no rows without a
// call (empty_on_null); otherwise the size-scaled cost and the prepare's are charged, and the kernel
// starts the stream.
func (db *engine) openHostSet(sp *srfPlan, env *evalEnv, m *costMeter) (*hostSetRun, error) {
	e := sp.args[0]
	fn := e.hostEntry(env.exec.session.env.hosts)
	run := &hostSetRun{fn: fn, cols: sp.hostCols, recordCols: sp.recordCols, m: m}
	if err := m.Checkpoint(); err != nil {
		return nil, err
	}
	args := make([]Value, len(e.sargs))
	anyNull := false
	for i, a := range e.sargs {
		v, err := a.eval(nil, env, m)
		if err != nil {
			return nil, err
		}
		anyNull = anyNull || v.kind == ValNull
		args[i] = v
	}
	if anyNull && e.hostStrict(fn) {
		run.done = true
		return run, nil
	}
	if err := fn.chargeSize(m, args); err != nil {
		return nil, err
	}
	if e.hostInfo != nil && e.hostInfo.prep != nil {
		if err := e.hostInfo.prep.settle(m); err != nil {
			return nil, err
		}
	}
	run.ctx.bindFunc(fn, env.exec, env.rng, m, e.hostColl, e.hostInfo, false)
	rows, err := fn.set.kernel(&run.ctx, coerceSigRow(e.hostArgs(), args))
	if err == nil {
		err = run.ctx.unreported()
	}
	if err != nil {
		if rows != nil {
			rows.Close()
		}
		return nil, err
	}
	if rows == nil {
		run.done = true
		return run, nil
	}
	run.rows = rows
	if err := m.Poll(); err != nil {
		run.close()
		return nil, err
	}
	return run, nil
}

// next pulls the stream's next row: the statement's cancellation and ceilings are checked before
// the kernel is asked for it, the row charges generated_row and the function's declared cost
// (guarded), and its values are checked against the columns (22000 for a wrong count or type, 22003
// for an integer outside its column's width). The stream is closed when it ends or fails.
func (r *hostSetRun) next() (storedRow, bool, error) {
	if r.done {
		return nil, false, nil
	}
	if err := r.m.Checkpoint(); err != nil {
		r.close()
		return nil, false, err
	}
	vals, ok, err := r.rows.Next(&r.ctx)
	if err == nil {
		err = r.ctx.unreported()
	}
	if err != nil || !ok {
		r.close()
		return nil, false, err
	}
	r.m.Charge(costs.GeneratedRow + r.fn.cost)
	if err := r.m.Guard(); err != nil {
		r.close()
		return nil, false, err
	}
	if len(vals) != len(r.cols) {
		r.close()
		return nil, false, newError(DataException, fmt.Sprintf("host function %s returned a row of %d values; its result has %d columns", r.fn.name, len(vals), len(r.cols)))
	}
	row := make(storedRow, len(vals))
	for i, v := range vals {
		c, err := checkGenericResult(r.fn, v, r.cols[i])
		if err != nil {
			r.close()
			return nil, false, err
		}
		if r.recordCols != nil {
			c, err = r.ctx.db.assignRecordColumn(&r.recordCols[i], c, r.ctx.rng, r.m)
			if err != nil {
				r.close()
				return nil, false, err
			}
		}
		row[i] = c
	}
	return row, true, nil
}

// close closes the kernel's stream, once.
func (r *hostSetRun) close() {
	r.done = true
	if r.rows != nil {
		rows := r.rows
		r.rows = nil
		rows.Close()
	}
}

// hostSetRows is a set-returning call's every row, for a plan that buffers its relations (a join, a
// sort, an aggregate): each row is admitted to the query's memory as it is pulled (memory.md §5.1).
func (db *engine) hostSetRows(sp *srfPlan, env *evalEnv, m *costMeter, mask []bool) ([]storedRow, error) {
	run, err := db.openHostSet(sp, env, m)
	if err != nil {
		return nil, err
	}
	defer run.close()
	var out []storedRow
	for {
		row, ok, err := run.next()
		if err != nil {
			return nil, err
		}
		if !ok {
			return out, nil
		}
		if err := m.admitRowMasked(row, mask); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
}

// hostSetStreamEligible reports a plan that streams its set-returning host call
// (execHostSetStream): one relation, the call, and nothing that needs all its rows — no join,
// aggregate, window, ORDER BY or DISTINCT. A LIMIT then stops pulling the kernel once it is filled.
func hostSetStreamEligible(plan *selectPlan) bool {
	return len(plan.rels) == 1 && plan.rels[0].srf != nil && plan.rels[0].srf.kind == srfHost &&
		len(plan.joins) == 0 && !plan.isAgg && !plan.hasWindow && len(plan.order) == 0 &&
		len(plan.orderExprs) == 0 && !plan.distinct && plan.distinctOn == 0
}

// execHostSetStream starts the call and returns an emitter that pulls its rows lazily
// (streaming.md §4): each pulled row is filtered and, past the OFFSET, emitted — charged row_produced
// and projected by the emitter's drive — so a LIMIT, or a Query consumer that stops, never asks the
// kernel for a row it does not use. Under full drain the rows and the cost are the buffered path's
// (materializeRelRows), which a join or sort over the call takes.
func (db *engine) execHostSetStream(plan *selectPlan, env *evalEnv, meter *costMeter) (emitter, error) {
	start := meter.Accrued
	run, err := db.openHostSet(plan.rels[0].srf, env, meter)
	if err != nil {
		return emitter{}, err
	}
	s := &hostSetStream{db: db, plan: plan, env: env, m: meter, run: run, genWork: meter.Accrued - start}
	if plan.offset != nil {
		s.offset = *plan.offset
	}
	end := int64(math.MaxInt64)
	if plan.limit != nil {
		end = *plan.limit
	}
	return emitter{sorted: &sortedRows{stream: s}, start: 0, end: end, mode: emitSorted}, nil
}

// hostSetStream is execHostSetStream's pull iterator: the call's rows through the WHERE and past the
// OFFSET.
type hostSetStream struct {
	db      *engine
	plan    *selectPlan
	env     *evalEnv
	m       *costMeter
	run     *hostSetRun
	offset  int64
	skipped int64
	// genWork and filterWork are the call's and the WHERE's work, which EXPLAIN ANALYZE attributes
	// to the SRF and Filter nodes when the stream closes.
	genWork, filterWork int64
	read, passed        int64
	closed              bool
}

func (s *hostSetStream) next() (storedRow, bool, error) {
	for {
		before := s.m.Accrued
		row, ok, err := s.run.next()
		s.genWork += s.m.Accrued - before
		if err != nil || !ok {
			return nil, false, err
		}
		s.read++
		if s.plan.filter != nil {
			before = s.m.Accrued
			keep, err := s.plan.filter.evalFilter(row, s.env, s.m)
			s.filterWork += s.m.Accrued - before
			if err != nil {
				s.run.close()
				return nil, false, err
			}
			if !keep {
				continue
			}
		}
		s.passed++
		if s.skipped < s.offset {
			s.skipped++
			continue
		}
		return row, true, nil
	}
}

func (s *hostSetStream) close() {
	s.run.close()
	if s.closed {
		return
	}
	s.closed = true
	if s.db.explainActual == nil {
		return
	}
	s.db.explainActual.selection(s.read, s.passed)
	root := selectActualRootNode(s.plan)
	if node := selectActualRelNode(s.plan.rels[0]); root != node {
		s.db.explainActual.record(node, s.genWork)
	}
	if s.plan.filter != nil && root != "Filter" {
		s.db.explainActual.recordParent("Filter", s.genWork+s.filterWork)
	}
}
