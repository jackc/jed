package jed

import (
	"bytes"
	"fmt"
	"slices"
)

func singleValuesInsertEligible(candidateCount int, hasConflict bool) bool {
	return candidateCount == 1 && !hasConflict
}

// Row mutation — INSERT / UPDATE / DELETE and ON CONFLICT (spec/design/constraints.md, upsert.md).
// This file holds secondary-index entry encoding (indexEntryKey/indexPrefixKey/gistEntries/ginEntries,
// exclusion-constraint probing), the ON CONFLICT arbiters and conflict plan (resolveArbiters/
// resolveOnConflict), executeInsert and its row engine (insertRows/runInsertRows/insertRowsOnConflict),
// executeDelete and executeUpdate (two-phase, all-or-nothing, PK re-keying), and RETURNING projection.

// resolvedKey is one index key element resolved for a statement's maintenance
// (spec/design/indexes.md §4): a plain column (Expr == nil — encoded from columns[Col].Type +
// colls[Col]) or a resolved expression (Expr != nil, carrying its rExpr, its encoding key Type,
// and its collation, evaluated against each row — unmetered — to yield the key value). Built once
// per statement by (*engine).resolveIndex from an indexDef.
type resolvedKey struct {
	Col  int                // column ordinal (column key)
	Expr *rExpr             // resolved expression (expression key)
	Ty   dataType           // result key type (expression key)
	Coll *compiledCollation // derived collation (expression key)
}

// resolvedIndex is an index resolved for one statement's maintenance: the def's identity (name /
// unique / kind) plus its per-element resolvedKeys. Owned (no borrow of the catalog).
type resolvedIndex struct {
	GistOps []gistOpclass
	Name    string
	Unique  bool
	Kind    indexKind
	Keys    []resolvedKey
	// Orders is each key element's sort order (indexes.md §11), parallel to Keys (always full length
	// here): the entry slot of element i is the encoding.md §2.16 ordered slot under Orders[i].
	Orders []keyOrder
	// Predicate is a PARTIAL index's resolved WHERE predicate (spec/design/indexes.md §9): evaluated
	// against each row (unmetered, like a key expression), a row is indexed / constrained ONLY when it
	// is TRUE. nil for an ordinary (full) index — every row is indexed.
	Predicate *rExpr
}

// keyOrder is key element i's sort order (ASC NULLS LAST when Orders is short — a resolvedIndex
// built without orders).
func (ri *resolvedIndex) keyOrder(i int) keyOrder {
	if i < len(ri.Orders) {
		return ri.Orders[i]
	}
	return keyOrder{}
}

type insertAlwaysTarget struct{ col, pos int }

// insertValuesPlan is the immutable, resolution-derived part of a plain INSERT ... VALUES. It owns
// no session, transaction, store, pager, parameter value, meter, or statement seam. A cache hit
// reuses this structure while all dynamic gates/evaluation remain in executeInsertValuesPlan.
type insertValuesPlan struct {
	table        *catTable
	colTypes     []colType
	pk           []int
	checks       []namedCheck
	viewChecks   []viewCheck
	defaultExprs []*rExpr
	rindexes     []resolvedIndex
	colls        []*compiledCollation
	provided     []int
	arity        int
	valueExprs   valueExprs
	retNodes     []*rExpr
	retNames     []string
	retTypes     []string
	ptys         []colType
	// partTypes is the unfinalized collection of a plan resolved as a part of a WITH with
	// data-modifying parts (stmtParams), whose binding the statement owns; ptys is then unset.
	partTypes      *paramTypes
	cacheable      bool
	alwaysTargeted []insertAlwaysTarget
}

// insertTargetSignature is schema-only: estimator revisions are deliberately absent because every
// successful INSERT advances them. database is the target snapshot/attachment identity; core keeps
// a prepared statement from crossing owning Database handles even if a target token were shared.
type insertTargetSignature struct {
	core     *sharedCore
	database *estimatorDatabaseIdentity
	catGen   uint64
	table    string
}

type insertCache struct {
	sig  insertTargetSignature
	plan *insertValuesPlan
}

func (db *engine) insertTargetSignature(dbScope *string, tableName string) (insertTargetSignature, bool) {
	table := tableName
	var snap *snapshot
	if dbScope == nil {
		if _, ok := db.tempSnap().tableByKey(table); ok {
			return insertTargetSignature{}, false
		}
		snap = db.readSnap()
	} else {
		switch *dbScope {
		case "temp":
			return insertTargetSignature{}, false
		case "main":
			snap = db.readSnap()
		default:
			snap = db.attachReadSnap(*dbScope)
		}
	}
	if snap == nil {
		return insertTargetSignature{}, false
	}
	if _, ok := snap.tableByKey(table); !ok {
		return insertTargetSignature{}, false
	}
	return insertTargetSignature{
		core: db.core, database: snap.estimatorIdentity, catGen: snap.catGen, table: table,
	}, true
}

// committedInsertTargetSignature is the fill guard: an explicit write transaction may publish a
// plan only while its visible target schema still exactly matches the committed base. Row writes do
// not change this signature, so the first INSERT in a long transaction can fill and the remainder
// can hit; working DDL (including unrelated catalog DDL) makes it differ and therefore cannot fill.
func (db *engine) committedInsertTargetSignature(dbScope *string, tableName string) (insertTargetSignature, bool) {
	table := tableName
	var snap *snapshot
	if dbScope == nil {
		if _, ok := db.tempSnap().tableByKey(table); ok {
			return insertTargetSignature{}, false
		}
		snap = db.committed
	} else {
		switch *dbScope {
		case "temp":
			return insertTargetSignature{}, false
		case "main":
			snap = db.committed
		default:
			snap = db.attachedCommitted[*dbScope]
		}
	}
	if snap == nil {
		return insertTargetSignature{}, false
	}
	if _, ok := snap.tableByKey(table); !ok {
		return insertTargetSignature{}, false
	}
	return insertTargetSignature{
		core: db.core, database: snap.estimatorIdentity, catGen: snap.catGen, table: table,
	}, true
}

func (db *engine) insertTargetSignatureMatches(dbScope *string, want insertTargetSignature) bool {
	got, ok := db.insertTargetSignature(dbScope, want.table)
	return ok && got.core == want.core && got.database == want.database &&
		got.catGen == want.catGen && got.table == want.table
}

// columnOrdinals returns the ordinals of a GIN index, which requires column keys.
func (r *resolvedIndex) columnOrdinals() []int {
	out := make([]int, len(r.Keys))
	for i, k := range r.Keys {
		if k.Expr != nil {
			panic("GIN index keys are plain columns")
		}
		out[i] = k.Col
	}
	return out
}

// resolvedToKeyType returns the order-preserving key Type an index-expression result encodes
// under, or ok=false when the result type is not key-encodable (a composite / json / jsonb /
// unknown result — 0A000 at CREATE INDEX). Every scalar is keyable (encoding.md §2); a keyable-scalar-
// element array/range is too.
func resolvedToKeyType(rt resolvedType) (dataType, bool) {
	switch rt.kind {
	case rtInt:
		return scalarT(rt.intTy), true
	case rtFloat32:
		return scalarT(scalarFloat32), true
	case rtFloat64:
		return scalarT(scalarFloat64), true
	case rtBool:
		return scalarT(scalarBool), true
	case rtText:
		return scalarT(scalarText), true
	case rtBpchar:
		return scalarT(scalarBpchar), true
	case rtDecimal:
		return scalarT(scalarDecimal), true
	case rtEnum:
		// An enum keys by its label's sort key (encoding.md §2.17).
		return enumT(rt.enum.Name), true
	case rtHost:
		// A host type keys as its class or custom key; a non-comparable one (json) has none, nor yet
		// does the jsonb class (host-types.md §2.3).
		return hostT(rt.host), rt.host.keyable()
	case rtArray:
		et, ok := resolvedToKeyType(*rt.elem)
		if ok && (et.Enum != nil || et.hostPath()) {
			return arrayT(et), true
		}
		if !ok || !et.isScalar() || !isKeyableScalarType(et.Scalar) {
			return dataType{}, false // a composite-element array is not keyable
		}
		return dataType{Array: &et}, true
	case rtRange:
		et, ok := resolvedToKeyType(*rt.elem)
		if !ok {
			return dataType{}, false
		}
		return dataType{Range: &et}, true
	default: // rtNull, rtComposite
		return dataType{}, false
	}
}

// indexSlotKey returns the BARE order-preserving key bytes for one index-key slot (a column ordinal
// or an expression key) of row, with present=false when the slot value is SQL-NULL (the caller writes
// the §2.2 tag). A column key uses the store's resolved colType (colTypes[col]), so a composite column
// recurses into its field codec (encoding.md §2.15); an expression key is never composite, so it stays
// on the by-name encodeTypedKey. Maintenance eval is unmetered (cost.md §3).
func indexSlotKey(key resolvedKey, colTypes []colType, colls []*compiledCollation, row storedRow, env *evalEnv) (present bool, b []byte, err error) {
	if key.Expr == nil {
		v := row[key.Col]
		if v.kind == ValNull {
			return false, nil, nil
		}
		b, err = encodeColTypeKey(colTypes[key.Col], v, colls[key.Col])
		if err != nil {
			return false, nil, err
		}
		return true, b, nil
	}
	v, err := key.Expr.eval(row, env, env.exec.session.scratchMeter()) // maintenance eval is unmetered (cost.md §3)
	if err != nil {
		return false, nil, err
	}
	if v.kind == ValNull {
		return false, nil, nil
	}
	b, err = encodeTypedKey(key.Ty, v, key.Coll)
	if err != nil {
		return false, nil, err
	}
	return true, b, nil
}

// indexEntryKey builds a secondary-index entry key (spec/design/indexes.md §3): each key element
// as the encoding.md §2.2 nullable slot — 0x00 + the slot's bare order-preserving key bytes when
// present, the lone 0x01 for NULL (always tagged, even for a NOT NULL column) — then the row's
// storage key as the suffix. A column key's value may be DEFERRED (ValUnfetched): a variable-width
// key column (text/bytea/decimal/a container) whose value spilled when its table record exceeded
// RECORD_MAX is lazily fetched once its leaf faults in from disk, and an UPDATE's new row carries
// unassigned columns over from the old row still deferred. The key encoders resolve it
// (residentValue), so maintenance computes the same entry bytes the INSERT wrote. An expression key
// evaluates against the row (§4), faulting a referenced spilled value in through the evaluator's
// unfetchedValue backstop.
func indexEntryKey(colTypes []colType, colls []*compiledCollation, rindex *resolvedIndex, storageKey []byte, row storedRow, env *evalEnv) ([]byte, error) {
	var out []byte
	for i, key := range rindex.Keys {
		present, b, err := indexSlotKey(key, colTypes, colls, row, env)
		if err != nil {
			return nil, err
		}
		// The §2.16 ordered slot: the order's presence tag + the slot's order-preserving key
		// (range-aware §2.11, composite §2.15, collated-text-aware §2.12), inverted for DESC — or the
		// order's NULL byte.
		order := rindex.keyOrder(i)
		if !present {
			out = append(out, order.nullTag())
			continue
		}
		out = order.pushPresent(out, b)
	}
	out = append(out, storageKey...)
	return out, nil
}

// indexRowQualifies reports whether a row is indexed by rindex (spec/design/indexes.md §9): always
// for an ordinary index, and for a PARTIAL index iff its WHERE predicate evaluates to TRUE (the 3VL
// WHERE rule — FALSE and NULL are excluded). The predicate eval is unmetered maintenance work (like
// a key expression's — cost.md §3), so a throwaway meter absorbs its charge.
func indexRowQualifies(rindex *resolvedIndex, row storedRow, env *evalEnv) (bool, error) {
	if rindex.Predicate == nil {
		return true, nil
	}
	v, err := rindex.Predicate.evalFilter(row, env, env.exec.session.scratchMeter())
	if err != nil {
		return false, err
	}
	return v, nil
}

// indexEntryKeys returns the index entries a row contributes (spec/design/gin.md §4/§5): exactly
// one for an ordered (B-tree) index — the §3 nullable-slot entry key — or one per DISTINCT non-NULL
// element for a GIN index. Every write path (build, INSERT, DELETE, UPDATE) treats an index
// uniformly as "a row maps to a set of entries." A PARTIAL index contributes the EMPTY set for a row
// whose predicate is not TRUE (spec/design/indexes.md §9), which is what makes INSERT/DELETE/UPDATE
// maintenance uniform (the UPDATE old-set/new-set diff handles a row entering/leaving/moving for
// free). colls (column-ordinal-indexed) selects each text key column's collated form (§2.12); a GIN
// term is always the C key (gin.md §4.2), so a GIN index never collates.
func indexEntryKeys(columns []catColumn, colTypes []colType, colls []*compiledCollation, rindex *resolvedIndex, storageKey []byte, row storedRow, env *evalEnv) ([][]byte, error) {
	if ok, err := indexRowQualifies(rindex, row, env); err != nil {
		return nil, err
	} else if !ok {
		return nil, nil // partial index: a non-qualifying row contributes no entry
	}
	if rindex.Kind == indexGin {
		return ginEntries(columns, colTypes, rindex.columnOrdinals(), storageKey, row)
	}
	if rindex.Kind == indexGist {
		return gistEntries(columns, rindex, storageKey, row, env)
	}
	ek, err := indexEntryKey(colTypes, colls, rindex, storageKey, row, env)
	if err != nil {
		return nil, err
	}
	return [][]byte{ek}, nil
}

// indexEntryKeysColumns returns the entry keys for a COLUMN-ONLY index, without an eval env
// (spec/design/indexes.md §4) — the collation-realign rebuild path, which runs on a snapshot with
// no engine to evaluate an expression key. An expression index is C-collated (its keys never
// change on a collation upgrade), so it is fail-closed 0A000 there; this asserts the index is
// plain-column and reuses the ordinary builder with a nil env (a column key never touches env).
func indexEntryKeysColumns(columns []catColumn, colTypes []colType, colls []*compiledCollation, def indexDef, storageKey []byte, row storedRow) ([][]byte, error) {
	cols := def.columnOrdinals()
	if cols == nil {
		panic("indexEntryKeysColumns called on an expression index")
	}
	keys := make([]resolvedKey, len(cols))
	for i, c := range cols {
		keys[i] = resolvedKey{Col: c}
	}
	ri := &resolvedIndex{Name: def.Name, Unique: def.Unique, Kind: def.Kind, Keys: keys, GistOps: def.gistOps(columns), Orders: def.keyOrders()}
	return indexEntryKeys(columns, colTypes, colls, ri, storageKey, row, nil)
}

// gistEntries builds one leaf key using the selected codec for each column or
// expression (gist.md §5.3). The partial predicate has already passed.
func gistEntries(columns []catColumn, index *resolvedIndex, storageKey []byte, row storedRow, env *evalEnv) ([][]byte, error) {
	ops := index.GistOps
	bound := make([]gistBound, len(index.Keys))
	for i, key := range index.Keys {
		var v Value
		var err error
		ty := key.Ty
		if key.Expr == nil {
			ty = columns[key.Col].Type
			v, err = residentValue(row[key.Col])
		} else {
			v, err = key.Expr.eval(row, env, env.exec.session.scratchMeter())
			if err == nil {
				v, err = residentValue(v)
			}
		}
		if err != nil {
			return nil, err
		}
		if v.kind == ValNull {
			return nil, nil // any NULL excluded column → row not indexed (the §7 NULL rule)
		}
		if ty.hostPath() && !ty.Host.gistScalar() {
			// A host opclass: the row body's LeafKey (host-types.md §7.1).
			g := ops[i].host
			if !g.usable() {
				return nil, missingGistErr(ty.Host)
			}
			hb := g.leafBound(hostGistBody(ty, v))
			if len(hb) > maxHostGistBound {
				return nil, newError(ProgramLimitExceeded, fmt.Sprintf("index row size %d exceeds maximum %d for index", len(hb), maxHostGistBound))
			}
			bound[i] = gistBound{host: g, hb: hb}
			continue
		}
		if ty.IsRange() {
			bound[i] = gistBound{rng: v.rangeVal()}
			continue
		}
		// scalar `=` opclass: the value's order-preserving KEY bytes (gist.md §6). The column is a
		// FIXED-WIDTH keyable (the gate), so the key encoding is collation-free and infallible.
		k, err := encodeKeyValue(ty.ScalarTy(), v, nil)
		if err != nil {
			panic("a fixed-width GiST scalar key is infallible (no collation)")
		}
		bound[i] = gistBound{smin: k, smax: k}
	}
	return [][]byte{gistLeafKey(ops, bound, storageKey)}, nil
}

// exclusionProbeQuery builds a row's EXCLUDE conjunction probe (spec/design/gist.md §7): one GiST
// query operand + strategy per excluded column, in the backing index's column order. Returns ok=false
// (the row is EXEMPT, never conflicts) when the NULL rule fires (any excluded column is NULL) or when
// a && element holds the empty range (empty && anything is FALSE, so the conjunction can never be
// TRUE — this also sidesteps the empty-range overlap-descend trap, gist.md §5). The query is fed to
// the resident GiST tree's search, whose leaf recheck IS the full conjunction, so a hit is a conflict.
func exclusionProbeQuery(columns []catColumn, exc exclusionConstraint, row storedRow) ([]gistQuery, []gistStrategy, bool, error) {
	q := make([]gistQuery, 0, len(exc.Elements))
	strats := make([]gistStrategy, 0, len(exc.Elements))
	for _, el := range exc.Elements {
		ci := el.Column
		v, err := residentValue(row[ci]) // an UPDATE's carried-over spilled range may be deferred
		if err != nil {
			return nil, nil, false, err
		}
		if v.kind == ValNull {
			return nil, nil, false, nil // NULL rule: exempt
		}
		switch el.Op {
		case exclHost:
			// A host opclass's operator (builtin-registration.md §7 step 7d): descend by its
			// Consistent; every candidate is rechecked by evaluating the operator.
			q = append(q, gistQuery{hostSym: el.Symbol, hostQ: v})
			strats = append(strats, gistHost)
		case exclOverlaps:
			if v.rangeVal().Empty {
				return nil, nil, false, nil // empty && anything is FALSE → exempt
			}
			q = append(q, gistQuery{rng: v.rangeVal()})
			strats = append(strats, gistOverlaps)
		case exclEqual:
			k, err := encodeKeyValue(columns[ci].Type.ScalarTy(), v, nil)
			if err != nil {
				panic("a fixed-width GiST scalar key is infallible (no collation)")
			}
			q = append(q, gistQuery{skey: k})
			strats = append(strats, gistEqual)
		}
	}
	return q, strats, true, nil
}

// exclusionPairConflicts reports whether the (expr_i op_i) conjunction holds between two rows
// (spec/design/gist.md §7). Used for the in-batch new-row-vs-new-row check (the resident GiST tree
// holds only stored rows). A NULL in any excluded column of either row, or an empty range under &&
// (rangeOverlaps of an empty range is FALSE), makes that element not-TRUE → no conflict. Returns true
// only when EVERY element is definitely TRUE.
func (db *engine) exclusionPairConflicts(columns []catColumn, chk *exclusionCheck, a, b storedRow) (bool, error) {
	for i, el := range chk.exc.Elements {
		ci := el.Column
		va, err := residentValue(a[ci])
		if err != nil {
			return false, err
		}
		vb, err := residentValue(b[ci])
		if err != nil {
			return false, err
		}
		if va.kind == ValNull || vb.kind == ValNull {
			return false, nil
		}
		var ok bool
		switch el.Op {
		case exclHost:
			if ok, err = db.exclusionHostHolds(chk, i, va, vb); err != nil {
				return false, err
			}
		case exclOverlaps:
			ok = rangeOverlaps(va.rangeVal(), vb.rangeVal())
		case exclEqual:
			ka, err := encodeKeyValue(columns[ci].Type.ScalarTy(), va, nil)
			if err != nil {
				panic("a fixed-width GiST scalar key is infallible")
			}
			kb, err := encodeKeyValue(columns[ci].Type.ScalarTy(), vb, nil)
			if err != nil {
				panic("a fixed-width GiST scalar key is infallible")
			}
			ok = bytes.Equal(ka, kb)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// ginElementAdmitted reports whether elem (a resolved array element type) is one a GIN (array_ops)
// index admits (spec/design/gin.md §3): every key scalar — the integers, boolean, uuid, date,
// timestamp, timestamptz, f32, f64, interval, text, bpchar, bytea, decimal — plus an enum, a keyable
// composite (every field, recursively, a key type), and jsonb. The GIN term IS the element's
// order-preserving key encoding (§4), self-delimiting for every one of them. A float term is the
// canonicalizing float-order-preserving key (encoding.md §2.8: -0 → +0, every NaN → one NaN), and an
// interval term the 16-byte interval-span-i128 span key (encoding.md §2.10: 1 mon, 30 days,
// 720:00:00 share one key), so term equality is exactly SQL = for both. A text term is the C (byte)
// key of its first 128 bytes (§4.2) whatever the column's collation — every collation is
// deterministic, so text = is byte identity — and a bpchar term the same over the value with its
// trailing spaces stripped. A bytea term is its key over its first 128 bytes, and a decimal term its
// value-based key (1.5 and 1.50 share it) cut at 128 bytes (§4.3). An enum, composite, or jsonb term
// is its key cut at 128 bytes (§4.6).
func ginElementAdmitted(elem colType) bool {
	switch {
	case elem.Host != nil:
		// A host element of any class: its terms are its class's (layout-classes.md §13.1). A built-in
		// with no scalar member whose inline values have no equality (json, jsonpath;
		// builtin-registration.md §3.6 item 5) has none, as its scalar had none.
		return !elem.Host.inline || elem.Host.comparable()
	case elem.Enum != nil:
		return true
	case elem.Composite:
		return elem.keyable()
	case elem.isScalar():
		// Every key scalar, and jsonb (its key is authored, §4.6): every scalar with an equality
		// (json and jsonpath have none, layout-classes.md §13.3 item 4; §13.7 7j item 3).
		return elem.Scalar.hasEquality()
	}
	return false
}

// isGistScalarType reports whether the scalar `=` GiST opclass admits this column type (gist.md §6):
// a type with an equality whose layout class has a constant key width (bool, int*, float*, bytes(n),
// interval — layout-classes.md §3), so the bound is [min,max] over the key bytes compared raw (no
// decode, no collation). Each such key is an equality key: equal values share it (-0 and +0, every
// NaN, '1 month' and '30 days'), so a bracket over key bytes finds every equal row.
// hostGistBody is the bytes a host GiST opclass's LeafKey sees for a value of ty (host-types.md §7.1;
// builtin-registration.md §7 step 7c): a bytes-class type's stored body, an integer- or bool-class
// type's key bytes (the order-preserving key encoding of its class, as a B-tree keys it).
func hostGistBody(ty dataType, v Value) string {
	if c := hostClassOfCode[ty.Host.ClassCode]; c == layoutBytes || c == layoutVarbytes {
		return v.str()
	}
	k, err := encodeKeyValue(ty.ScalarTy(), v, nil)
	if err != nil {
		panic("an integer or bool key is infallible (no collation)")
	}
	return string(k)
}

func isGistScalarType(ty dataType) bool {
	if ty.hostPath() {
		return ty.Host.gistScalar()
	}
	s, ok := ty.AsScalar()
	return ok && s.hasEquality() && s.classKeyWidth() > 0
}

// isGistDeferredScalarType reports a keyable scalar the GiST scalar `=` opclass will eventually admit
// but defers this slice (gist.md §6/§11): a type with an equality of the varbytes or decimal class
// (text, bpchar, bytea, decimal), whose key is variable-width or collation-sensitive. A column of one
// is 0A000 ("not supported yet"), not 42704.
func isGistDeferredScalarType(ty dataType) bool {
	s, ok := ty.AsScalar()
	if !ok && ty.Host != nil && (ty.Host.preloaded() || ty.Host.entry.carriesClass()) && ty.Array == nil {
		// A preloaded type (bytea) answers as the built-in type it was (layout-classes.md §13.7), by
		// its class's carrier (it has no scalar member, builtin-registration.md §3.6 item 5), when it has
		// an equality (json has none); a host type of a decimal class as decimal does (§7 step 6c
		// item 6d).
		s, ok = hostClassCarrier(ty.Host.entry.class()), ty.equatable()
	}
	return ok && s.hasEquality() && (s.isClass(layoutVarbytes) || s.isClass(layoutDecimal))
}

// ginEntries builds a GIN index's entry keys for one row (spec/design/gin.md §4): one entry per
// DISTINCT non-NULL array element — [tag] ‖ 0x00 ‖ encode(element) ‖ storage_key, NO presence tag (a
// term is never NULL) and an empty payload. An array with no element carries the empty item
// [tag] ‖ 0x02 ‖ storage_key instead (format v64, so <@ can enumerate it); a NULL array column value
// and an array of only NULL elements yield no entries (no accelerated operator can be TRUE on them).
// Returned sorted by posting prefix, so the per-row order is deterministic. array_ops over any
// admitted element type (§3).
//
// A jsonb column (jsonb_ops, gin.md §2.1/§4.1) contributes one entry per DISTINCT term of its
// document (ginJsonbIndexTerms) instead; a NULL document yields none.
//
// A multi-column index (gin.md §4.4) prefixes each column's posting prefixes with its column tag —
// the 0-based key position as one byte — so the entries are tag ‖ prefix ‖ storage key.
func ginEntries(columns []catColumn, colTypes []colType, cols []int, storageKey []byte, row storedRow) ([][]byte, error) {
	var out [][]byte
	for pos, ci := range cols {
		// A large array / document spills like any variable-width value, so a stored row's value may
		// be deferred; it must be resolved — skipping it would silently drop (or fail to remove) its
		// posting entries.
		v, err := residentValue(row[ci])
		if err != nil {
			return nil, err
		}
		opclass, ok := ginOpclassFor(columns[ci].Type)
		if !ok {
			panic("a GIN index column has an operator class (CREATE INDEX / ALTER gate)")
		}
		tag, tagged := ginColumnTag(len(cols), pos)
		var terms [][]byte
		if opclass.host != nil {
			// A host GIN opclass (builtin-registration.md §7 step 7e): ExtractValue's terms, framed.
			if v.kind != ValNull {
				terms = ginHostTerms(opclass.host.extractValue([]byte(hostGistBody(columns[ci].Type, v))))
			}
			for i, t := range terms {
				terms[i] = ginPostingPrefix(tag, tagged, opclass, t)
			}
		} else if !opclass.jsonb && v.kind == ValArray && len(v.arrayVal().Elements) == 0 {
			// An array with no element at all carries the empty item (gin.md §4, format v64); an
			// array of only NULL elements and a NULL value carry nothing.
			terms = [][]byte{ginEmptyItemPrefix(tag, tagged)}
		} else {
			if terms, err = ginValueTerms(opclass, colTypes[ci], v); err != nil {
				return nil, err
			}
			for i, t := range terms {
				terms[i] = ginPostingPrefix(tag, tagged, opclass, t)
			}
		}
		out = append(out, ginEntriesFromTerms(terms, storageKey)...)
	}
	return out, nil
}

// ginMaxKeyColumns is the most key columns a GIN index takes (gin.md §4.4) — PostgreSQL's
// INDEX_MAX_KEYS; each entry's column tag is one byte.
const ginMaxKeyColumns = 32

// ginColumnTag is the column tag a GIN index over keyCount columns prefixes to the terms of its key
// position pos (gin.md §4.4): none (ok=false) for a single-column index, else the position as one
// byte — PostgreSQL's per-entry attribute number, 0-based.
func ginColumnTag(keyCount, pos int) (byte, bool) {
	if keyCount <= 1 {
		return 0, false
	}
	return byte(pos), true
}

// ginCatNormKey is the array_ops category byte of an element term (gin.md §4, format v64):
// PostgreSQL's GIN_CAT_NORM_KEY.
const ginCatNormKey byte = 0x00

// ginCatEmptyItem is the array_ops empty item's whole posting prefix (gin.md §4, format v64):
// PostgreSQL's GIN_CAT_EMPTY_ITEM, carried by a row whose array has no element.
const ginCatEmptyItem byte = 0x02

// ginPostingPrefix is an opclass term's posting prefix in an index (gin.md §4/§4.4), a fresh slice:
// a multi-column index's column tag (when tagged), then — for array_ops — the element category
// byte, then the term. A jsonb_ops term is its own prefix.
func ginPostingPrefix(tag byte, tagged bool, opclass ginOpclass, term []byte) []byte {
	out := make([]byte, 0, len(term)+2)
	if tagged {
		out = append(out, tag)
	}
	if !opclass.jsonb && opclass.host == nil {
		out = append(out, ginCatNormKey)
	}
	return append(out, term...)
}

// ginEmptyItemPrefix is the empty item's posting prefix under a multi-column index's column tag
// (when tagged) — gin.md §4/§4.4.
func ginEmptyItemPrefix(tag byte, tagged bool) []byte {
	if tagged {
		return []byte{tag, ginCatEmptyItem}
	}
	return []byte{ginCatEmptyItem}
}

// ginOpclass is a GIN column's operator class (gin.md §2/§2.1): jsonb_ops for a jsonb column, else
// array_ops over an array of an admitted element (whose key encoding is each term — the term
// functions take the column's resolved colType for it).
type ginOpclass struct {
	jsonb bool
	// host is a host type's own GIN opclass (builtin-registration.md §7 step 7e), whose terms are
	// its routines' bytes, each framed by ginHostTerms.
	host *hostGinEntry
}

// ginOpclassFor is the GIN operator class a column type implies, or ok=false when it has none: jsonb,
// or any array (whether a GIN index admits its element is ginElementAdmitted's gate).
func ginOpclassFor(ty dataType) (ginOpclass, bool) {
	if ty.IsJsonb() {
		return ginOpclass{jsonb: true}, true
	}
	if ty.Array == nil {
		if ty.hostPath() && ty.Host.entry != nil && ty.Host.entry.unavailable == "" && ty.Host.entry.gin != nil {
			return ginOpclass{host: ty.Host.entry.gin}, true
		}
		return ginOpclass{}, false
	}
	return ginOpclass{}, true
}

// ginHostTerms frames a host GIN opclass's terms (builtin-registration.md §7 step 7e): each its first
// ginMaxTermBytes bytes under the terminated escape (encoding.md §2.6), so a term is self-delimiting
// before the storage key; deduplicated and in ascending byte order. A cut term may stand for several
// (the recheck decides).
func ginHostTerms(raw [][]byte) [][]byte {
	terms := make([][]byte, 0, len(raw))
	for _, t := range raw {
		if len(t) > ginMaxTermBytes {
			t = t[:ginMaxTermBytes]
		}
		terms = append(terms, encodeTerminated(t))
	}
	slices.SortFunc(terms, bytes.Compare)
	return slices.CompactFunc(terms, bytes.Equal)
}

// ginValueTerms is one resident value's GIN term set (gin.md §4): its distinct terms in ascending
// byte order — an array's non-NULL element terms, or a jsonb document's jsonb_ops terms. A NULL value
// has none. The entries of a GIN index and ANALYZE's term counts (statistics.md §4.5) share this one
// extraction. col is the column's resolved type, whose element type keys an array's terms.
func ginValueTerms(opclass ginOpclass, col colType, v Value) ([][]byte, error) {
	if opclass.jsonb {
		if v.kind != ValJSONB {
			return nil, nil
		}
		return ginJsonbIndexTerms(v.jsonb()), nil
	}
	if v.kind != ValArray || col.Elem == nil {
		return nil, nil
	}
	// Dedup by the encoded term (the key is canonical under SQL =: a float -0/+0 or two NaNs, or
	// span-equal intervals like 1 mon/30 days, share one key — so byte-dedup == =-dedup, and
	// byte-sort == value-sort) generically over every admitted element type.
	seen := make(map[string]bool)
	var terms [][]byte
	for _, el := range v.arrayVal().Elements {
		if el.kind == ValNull {
			continue // a NULL element carries no term; a non-admitted element is impossible under the gate
		}
		t, err := ginElementTerm(*col.Elem, el)
		if err != nil {
			return nil, err
		}
		if !seen[string(t)] {
			seen[string(t)] = true
			terms = append(terms, t)
		}
	}
	slices.SortFunc(terms, bytes.Compare)
	return terms, nil
}

// ginElementTerm is the array_ops term of one non-NULL element (gin.md §4): the element type's
// order-preserving key encoding. A text element keys its C (byte) form over its first
// ginMaxTermBytes bytes (§4.2) — never the column collation's sort key, since text = is byte
// identity under every collation — so the key encoding never collates. A bpchar element (and a
// text query value against one) is stripped of its trailing spaces first. A bytea element keys its
// first ginMaxTermBytes raw bytes the same way, and a decimal element keeps the first ginMaxTermBytes
// bytes of its value-based key (§4.3); an enum, composite (its fields from elem), or jsonb element
// the first ginMaxTermBytes bytes of its key (§4.6). It fails only on a value whose kind disagrees
// with elem (XX001, a corrupt page).
func ginElementTerm(elem colType, v Value) ([]byte, error) {
	cut := func(b []byte) []byte {
		if len(b) > ginMaxTermBytes {
			b = b[:ginMaxTermBytes]
		}
		return b
	}
	if c, ok := v.hostCarried(); ok {
		// A float, decimal, interval or jsonb class's element: its class's built-in term.
		v = c
	}
	if v.kind == ValHost {
		// A host element's term is its class's term (layout-classes.md §13.1): a varbytes body's
		// (bytea's, the preloaded type, among them) is its first ginMaxTermBytes bytes, terminated;
		// elem's Scalar is any other class's carrier. A custom-key element's term is its key, framed
		// as a varbytes body (host-types.md §2.3).
		if v.isBytea() {
			return encodeTerminated(cut([]byte(v.str()))), nil
		}
		if k, ok := hostKeyBytes(v); ok {
			return encodeTerminated(cut(k)), nil
		}
		if !v.hostInline() && elem.Scalar == carrierVarbytes {
			// A varbytes element: its use's class (layout-classes.md §13.7 7i), whatever its type's.
			return encodeTerminated(cut([]byte(v.str()))), nil
		}
		if !v.hostInline() {
			// A bytes(n) element: its n raw bytes, uncut, the key of the use's class (gin.md §1).
			return []byte(v.str()), nil
		}
		v = v.hostCarrier()
	}
	var key []byte
	switch {
	case elem.isScalar() && elem.Scalar == scalarBpchar && (v.kind == ValBpchar || v.kind == ValText):
		// Equal under either comparison, equal stripped (gin.md §4.2).
		return encodeTerminated(cut([]byte(bpcharTrim(v.str())))), nil
	case v.kind == ValText:
		return encodeTerminated(cut([]byte(v.str()))), nil
	case v.kind == ValDecimal:
		key = v.decimal().encodeKey()
	case v.kind == ValJSONB:
		key = jsonbKey(v.jsonb())
	case elem.Composite:
		if v.kind != ValComposite {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		var err error
		if key, err = encodeColTypeKey(elem, v, nil); err != nil {
			return nil, err
		}
	case elem.Enum != nil:
		if v.kind != ValEnum {
			return nil, newError(DataCorrupted, "a key value does not match its column type")
		}
		key = enumKeyBody(v.enumLabel())
	default:
		var err error
		if key, err = encodeKeyValue(elem.Scalar, v, nil); err != nil {
			return nil, err
		}
	}
	// A decimal, enum, composite, or jsonb key keeps its first ginMaxTermBytes bytes (gin.md
	// §4.3/§4.6); every other key is fixed-width and shorter.
	return cut(key), nil
}

// ginEntriesFromTerms appends the row's storage key to each term of a deduplicated, byte-sorted term
// set — the GIN entry keys term ‖ storage_key (gin.md §4), in ascending entry order.
func ginEntriesFromTerms(terms [][]byte, storageKey []byte) [][]byte {
	entries := make([][]byte, 0, len(terms))
	for _, t := range terms {
		entry := append(append([]byte{}, t...), storageKey...)
		entries = append(entries, entry)
	}
	return entries
}

type indexMove struct {
	removals, insertions [][]byte
	oldLen, newLen       int
}

// GIN terms are byte-sorted and distinct. Other indexes produce at
// most one entry per row. Compact both owned slices in a single pass.
func indexChanges(old, newKeys [][]byte) ([][]byte, [][]byte) {
	removed, added := old[:0], newKeys[:0]
	for len(old) > 0 && len(newKeys) > 0 {
		switch bytes.Compare(old[0], newKeys[0]) {
		case -1:
			removed = append(removed, old[0])
			old = old[1:]
		case 1:
			added = append(added, newKeys[0])
			newKeys = newKeys[1:]
		default:
			old = old[1:]
			newKeys = newKeys[1:]
		}
	}
	return append(removed, old...), append(added, newKeys...)
}

// indexPrefixKey builds a row's UNIQUENESS PROBE KEY for one unique index
// (spec/design/indexes.md §8): the §3 entry key's slot prefix — without the storage-key
// suffix — or ok=false when any component is NULL (NULLS DISTINCT: such a tuple never
// conflicts). Two rows conflict iff they yield the same prefix.
func indexPrefixKey(colTypes []colType, colls []*compiledCollation, rindex *resolvedIndex, row storedRow, env *evalEnv) ([]byte, bool, error) {
	// A partial index constrains only its qualifying rows (indexes.md §9): a non-qualifying row is
	// exempt from uniqueness, exactly like a NULL-bearing prefix (ok=false).
	if ok, err := indexRowQualifies(rindex, row, env); err != nil {
		return nil, false, err
	} else if !ok {
		return nil, false, nil
	}
	var out []byte
	for i, key := range rindex.Keys {
		present, b, err := indexSlotKey(key, colTypes, colls, row, env)
		if err != nil {
			return nil, false, err
		}
		if !present {
			return nil, false, nil // NULLS DISTINCT: a NULL slot never conflicts
		}
		// the order's present slot (§2.16) — the same bytes the entry key carries
		out = rindex.keyOrder(i).pushPresent(out, b)
	}
	return out, true, nil
}

// uniqueProbeBound is the half-open byte range [prefix, byte-successor(prefix)) — every
// index entry whose slot prefix equals prefix (the suffix makes tree keys unique, so
// equal prefixes sit adjacent). The uniqueness probes range over it (indexes.md §8).
func uniqueProbeBound(prefix []byte) keyBound {
	return keyBound{lo: prefix, loInc: true, hi: prefixSuccessor(prefix), hiInc: false}
}

// executeInsert analyzes and runs an INSERT whose rows come from a VALUES list or a SELECT
// (spec/design/grammar.md §12 / §24). An optional column list names the target columns (unknown
// → 42703, duplicate → 42701); an unlisted column, or a DEFAULT keyword slot, takes the column's
// stored default else NULL. Each value is type-checked (NULL into NOT NULL traps 23502; an integer
// outside the column type's range traps 22003 — CLAUDE.md §8); a duplicate primary key traps
// 23505. An INSERT is two-phase / all-or-nothing, mirroring UPDATE: every row is validated —
// including its storage key — before any row is inserted, so a mid-batch failure stores nothing.
// The two sources differ only in where the candidate rows come from and in cost: VALUES is zero
// (literals + constant defaults), SELECT is the embedded query's accrued cost. The SELECT source
// additionally validates output arity (42601) and per-column type assignability (42804) up front,
// before any row is produced — so both fire even over an empty source.
// encodePkKey is a row's PRIMARY-KEY STORAGE KEY (spec/design/encoding.md §2.3): the
// concatenation of the members' bare encodings in key order. Each component is either
// fixed-width or self-delimiting (text/bytea terminate §2.4/§2.6, a range framed §2.11, a composite
// framed §2.15), so the concatenation stays self-delimiting and bytes.Compare equals the tuple's
// logical order. Each member is encoded by the resolved-type encodeColTypeKey (so a range/array/
// composite member recurses into its element/field codec); colTypes (column-ordinal-indexed, from
// the store) is the vehicle that carries a composite member's field list — the by-name dataType
// cannot (composite.md §2). Shared by the INSERT duplicate check and the ON CONFLICT arbiter probe
// (upsert.md §3); a PK column is NOT NULL, so there is no presence tag at the top level.
func encodePkKey(colTypes []colType, pk []int, colls []*compiledCollation, row storedRow) ([]byte, error) {
	var key []byte
	for _, i := range pk {
		b, err := encodeColTypeKey(colTypes[i], row[i], colls[i])
		if err != nil {
			return nil, err
		}
		key = append(key, b...)
	}
	return key, nil
}

// arbiter is which uniqueness constraint an ON CONFLICT arbitrates (spec/design/upsert.md §2):
// the primary key (isPK), a unique index by position in table.Indexes (indexPos), or an exclusion
// constraint by position in table.Exclusions (isExclusion/exclusionPos).
type arbiter struct {
	isPK     bool
	indexPos int
	// isExclusion marks an EXCLUDE constraint arbiter, by position in table.Exclusions
	// (exclusionPos) — named by ON CONSTRAINT, and legal only with DO NOTHING
	// (spec/design/upsert.md §2, PostgreSQL's 42809 for DO UPDATE).
	isExclusion  bool
	exclusionPos int
}

// conflictPlan is a resolved ON CONFLICT clause (spec/design/upsert.md), built by resolveOnConflict.
type conflictPlan struct {
	// arbiters are the arbiter constraints whose violation triggers the action, in the upsert.md §2
	// order (primary key, then unique indexes in catalog order). Empty only with DO NOTHING and no
	// target (any uniqueness conflict is then skipped); an ON CONSTRAINT target names exactly one.
	arbiters []arbiter
	// doUpdate true = DO UPDATE (assignments + filter); false = DO NOTHING.
	doUpdate    bool
	assignments []assignPlan
	filter      *rExpr
	// generated is the stored generated columns the DO UPDATE recomputes, one slot per column
	// (generated-columns.md §3.2): those reading a SET target. nil when none.
	generated []*rExpr
	// visibility is, through a view, the WHERE of every view in the chain, nearest the table first,
	// which the existing row must pass before the update (views.md §15.7, 55000). nil on a table.
	visibility []viewCheck
}

// written reports whether the DO UPDATE writes column i: an assigned column or a recomputed
// generated one.
func (p *conflictPlan) written(i int) bool {
	for _, a := range p.assignments {
		if a.idx == i {
			return true
		}
	}
	return p.generated != nil && p.generated[i] != nil
}

// checkConflictOrdering is the written-ordering check on one ON CONFLICT inference element
// (spec/design/upsert.md §2), raised before the element's column is looked up — PostgreSQL's
// order: ASC/DESC, then NULLS FIRST|LAST, each 42P10.
func checkConflictOrdering(c conflictColumn) error {
	if c.Ordering {
		return newError(InvalidColumnReference, "ASC/DESC is not allowed in ON CONFLICT clause")
	}
	if c.Nulls {
		return newError(InvalidColumnReference, "NULLS FIRST/LAST is not allowed in ON CONFLICT clause")
	}
	return nil
}

// checkConflictNames is the decoration-name check on one ON CONFLICT inference element
// (spec/design/upsert.md §2), after its column is found: the collation must be C or loaded, the
// operator class one of jed's B-tree classes — each 42704.
func checkConflictNames(catalog *engine, c conflictColumn) error {
	if c.Collation != nil {
		if _, err := resolveCollationName(catalog, *c.Collation); err != nil {
			return err
		}
	}
	if c.Opclass != nil && canonicalBtreeOpclass(*c.Opclass) == "" {
		return newError(UndefinedObject, fmt.Sprintf(
			"operator class \"%s\" does not exist for access method \"btree\"", *c.Opclass))
	}
	return nil
}

// canonicalBtreeOpclass resolves a B-tree operator-class name to the class jed keys with
// (spec/design/upsert.md §2): a scalar's default class, a container's polymorphic class, or
// varchar_ops — PostgreSQL's alias of text_ops (same family and input type). "" names no jed class.
func canonicalBtreeOpclass(name string) string {
	switch name {
	case "varchar_ops":
		return "text_ops"
	case "array_ops", "range_ops", "record_ops", "enum_ops":
		return name
	}
	for _, s := range allScalarTypes() {
		if op := s.BtreeOpclass(); op != "" && op == name {
			return op
		}
	}
	// A built-in with no scalar member (uuid) keys by its column's class, named for the type
	// (columnBtreeOpclass; builtin-registration.md §3.6 item 5) — one with an equality: json and
	// jsonpath have no B-tree class (42704), as when their scalars named none.
	for _, t := range builtinTypes {
		if e := t.interned; e.scalar == scalarNone && e.comparable() && name == e.name+"_ops" {
			return name
		}
	}
	return ""
}

// columnBtreeOpclass is the B-tree operator class a column's keys use: its type's default class
// (upsert.md §2).
func columnBtreeOpclass(t dataType) string {
	switch {
	case t.IsArray():
		return "array_ops"
	case t.IsRange():
		return "range_ops"
	case t.IsComposite():
		return "record_ops"
	case t.IsEnum():
		return "enum_ops"
	case t.IsHost() && !t.equatable():
		// A type with no equality (json) has no btree class (json.md §5).
		return ""
	case t.IsHost():
		return t.Host.Name + "_ops"
	case t.IsRecord():
		return ""
	}
	return t.Scalar.BtreeOpclass()
}

// keyDecorationsHold reports whether index keys of type t under keyCollation ("" is C) satisfy an
// inference element's decorations (upsert.md §2): a COLLATE needs a collatable key (text / bpchar,
// or an array of either) under that collation, an operator class needs the key type's default
// class. Every jed key over a column shares the column's collation and class, and an expression
// key's are its result's, so this depends on the key alone.
func keyDecorationsHold(t dataType, keyCollation string, c conflictColumn) bool {
	if c.Collation != nil {
		et := t
		if et.IsArray() {
			et = *et.Array
		}
		collatable := et.isScalar() && (et.Scalar == scalarText || et.Scalar == scalarBpchar)
		effective := keyCollation
		if effective == "" {
			effective = "C"
		}
		if !collatable || effective != *c.Collation {
			return false
		}
	}
	if c.Opclass != nil && canonicalBtreeOpclass(*c.Opclass) != columnBtreeOpclass(t) {
		return false
	}
	return true
}

// inferKey is one resolved ON CONFLICT inference element (upsert.md §2): a column of the target
// table (expr nil, col its ordinal), or an expression over its columns (resolved and
// constant-folded like an index expression key).
type inferKey struct {
	col  int
	expr *rExpr
	elem conflictColumn
}

// resolveArbiters resolves an ON CONFLICT target into its arbiters (spec/design/upsert.md §2). An
// inference list resolves element by element — the written ordering (42P10), then the column
// (42703) or the expression (resolved against the table like an index expression key, or against
// the view's columns for a write through vw — views.md §15.7), then the collation / operator-class
// names (42704) — then the WHERE index_predicate resolves the same way, and only then are the
// unique indexes / primary key matched: every inferable one is an arbiter, primary key first, then
// the unique indexes in catalog order; none is 42P10. ON CONSTRAINT name names one unique index,
// the synthesized <table>_pkey, or an exclusion constraint (miss 42704; always 42704 through a
// view). No target → no arbiters (legal only with DO NOTHING).
func (db *engine) resolveArbiters(table *catTable, vw *viewWrite, target *conflictTarget, indexPredicate *exprNode) ([]arbiter, error) {
	if target == nil {
		return nil, nil
	}
	if target.IsConstraint {
		if vw != nil {
			return nil, newError(UndefinedObject, fmt.Sprintf(
				"constraint %s for table %s does not exist", target.Constraint, vw.view))
		}
		arb, err := resolveConstraintArbiter(table, target.Constraint)
		if err != nil {
			return nil, err
		}
		return []arbiter{arb}, nil
	}
	// The scope elements and the predicate resolve in: the table's columns (an index expression's
	// scope), or the view's, each denoting its base column or read-only select item.
	s := writeTargetScope(db, table, vw, nil)
	s.storageCollation = true
	resolveExpr := func(e exprNode) (*rExpr, error) {
		if err := rejectIndexPredicateStructure(e); err != nil {
			return nil, err
		}
		pt := &paramTypes{indexContext: true}
		node, _, err := resolve(s, e, nil, &aggCtx{collecting: false}, pt)
		if err != nil {
			return nil, err
		}
		return foldConstants(s, node), nil
	}
	elems := make([]inferKey, 0, len(target.Columns))
	for _, c := range target.Columns {
		if err := checkConflictOrdering(c); err != nil {
			return nil, err
		}
		key := inferKey{col: -1, elem: c}
		var node *rExpr
		switch {
		case c.Expr == nil && vw == nil:
			idx := table.ColumnIndex(c.Name)
			if idx < 0 {
				return nil, undefinedColumn(c.Name)
			}
			key.col = idx
		case c.Expr == nil:
			found := false
			for _, col := range vw.top.columns {
				if col.Name == c.Name {
					found = true
					break
				}
			}
			if !found {
				return nil, undefinedColumn(c.Name)
			}
			n, err := resolveExpr(exprNode{Kind: exprColumn, Column: c.Name})
			if err != nil {
				return nil, err
			}
			node = n
		default:
			n, err := resolveExpr(*c.Expr)
			if err != nil {
				return nil, err
			}
			node = n
		}
		if node != nil {
			if node.kind == reColumn {
				key.col = node.index
			} else {
				key.expr = node
			}
		}
		if err := checkConflictNames(db, c); err != nil {
			return nil, err
		}
		elems = append(elems, key)
	}
	var filter *rExpr
	if indexPredicate != nil {
		f, err := resolveExpr(*indexPredicate)
		if err != nil {
			return nil, err
		}
		filter = f
	}

	want := make(map[int]struct{}, len(elems))
	hasExpr := false
	// A column element's decorations hold for every index or none (a key over a column has the
	// column's collation and class); one that fails rules out every index (upsert.md §2).
	columnsHold := true
	for _, k := range elems {
		if k.expr != nil {
			hasExpr = true
			continue
		}
		want[k.col] = struct{}{}
		col := &table.Columns[k.col]
		if !keyDecorationsHold(col.Type, col.Collation, k.elem) {
			columnsHold = false
		}
	}
	if !columnsHold {
		return nil, noMatchingArbiter()
	}
	var arbiters []arbiter
	pk := table.PKIndices()
	if !hasExpr && len(pk) > 0 && sameIntSet(pk, want) {
		arbiters = append(arbiters, arbiter{isPK: true})
	}
	for i, def := range table.Indexes {
		if !def.Unique {
			continue
		}
		var plain []int
		indexHasExpr := false
		for _, k := range def.Keys {
			if c, ok := k.asColumn(); ok {
				plain = append(plain, c)
			} else {
				indexHasExpr = true
			}
		}
		if !sameIntSet(plain, want) || indexHasExpr != hasExpr {
			continue
		}
		// A partial index needs a WHERE that implies its predicate.
		if def.Predicate != nil && (filter == nil || !db.partialIndexImplied(filter, table, 0, def)) {
			continue
		}
		if hasExpr {
			// An index whose stored text does not parse cannot be resolved, so it matches nothing.
			rindex, err := db.resolveIndex(table, def)
			if err != nil {
				continue
			}
			var keys []resolvedKey
			for _, k := range rindex.Keys {
				if k.Expr != nil {
					keys = append(keys, k)
				}
			}
			// Every element equals a key that satisfies its decorations, and every key equals an
			// element (PostgreSQL's infer_arbiter_indexes).
			matched := true
			for _, e := range elems {
				if e.expr == nil {
					continue
				}
				hit := false
				for _, k := range keys {
					coll := ""
					if k.Coll != nil {
						coll = k.Coll.Name
					}
					if rexprEqShifted(e.expr, k.Expr, 0) && keyDecorationsHold(k.Ty, coll, e.elem) {
						hit = true
						break
					}
				}
				if !hit {
					matched = false
					break
				}
			}
			if matched {
				for _, k := range keys {
					hit := false
					for _, e := range elems {
						if e.expr != nil && rexprEqShifted(e.expr, k.Expr, 0) {
							hit = true
							break
						}
					}
					if !hit {
						matched = false
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		arbiters = append(arbiters, arbiter{indexPos: i})
	}
	if len(arbiters) == 0 {
		return nil, noMatchingArbiter()
	}
	return arbiters, nil
}

// noMatchingArbiter is the 42P10 of an inference target no unique index / primary key matches
// (upsert.md §2).
func noMatchingArbiter() error {
	return newError(InvalidColumnReference,
		"there is no unique or exclusion constraint matching the ON CONFLICT specification")
}

// resolveConstraintArbiter resolves ON CONSTRAINT name (upsert.md §2): the synthesized
// <table>_pkey, else a unique constraint index, else an exclusion constraint of that name; a miss
// is 42704.
func resolveConstraintArbiter(table *catTable, name string) (arbiter, error) {
	if len(table.PKIndices()) > 0 && name == pkeyName(table.Name) {
		return arbiter{isPK: true}, nil
	}
	for i, def := range table.Indexes {
		if def.isUniqueConstraint() && def.Name == name {
			return arbiter{indexPos: i}, nil
		}
	}
	for i, e := range table.Exclusions {
		if e.Name == name {
			return arbiter{isExclusion: true, exclusionPos: i}, nil
		}
	}
	return arbiter{}, newError(UndefinedObject, fmt.Sprintf(
		"constraint %s for table %s does not exist", name, table.Name))
}

// sameIntSet reports whether the slice's values (as a set) equal the given set.
func sameIntSet(s []int, set map[int]struct{}) bool {
	seen := make(map[int]struct{}, len(s))
	for _, v := range s {
		seen[v] = struct{}{}
	}
	if len(seen) != len(set) {
		return false
	}
	for v := range seen {
		if _, ok := set[v]; !ok {
			return false
		}
	}
	return true
}

// arbiterKey is the arbiter key of a candidate row (spec/design/upsert.md §3): the storage key for
// a PK arbiter (never NULL), or the unique-index prefix for an index arbiter (the bool is false
// when a nullable arbiter column is NULL — NULLS DISTINCT, so the row never conflicts). colTypes is
// the table's resolved column types (composite PK/index columns key through their field codec, §2.15).
func arbiterKey(arb *arbiter, colTypes []colType, pk []int, colls []*compiledCollation, rindexes []resolvedIndex, row storedRow, env *evalEnv) ([]byte, bool, error) {
	if arb.isPK {
		k, err := encodePkKey(colTypes, pk, colls, row)
		if err != nil {
			return nil, false, err
		}
		return k, true, nil
	}
	return indexPrefixKey(colTypes, colls, &rindexes[arb.indexPos], row, env)
}

// resolveOnConflict resolves an ON CONFLICT clause (spec/design/upsert.md §2/§5) into a
// conflictPlan: the arbiters, plus — for DO UPDATE — the resolved SET assignment plans and the
// optional WHERE filter, both resolved against the [existing | excluded] scope. Threads the
// statement ptypes so a $N in a SET/WHERE unifies with the rest of the INSERT. For an INSERT
// through an updatable view (vw, views.md §15.7) the target resolves in the view's columns and the
// scope exposes them, on the existing row and on `excluded`; the SET columns were already
// retargeted at the base table.
func (db *engine) resolveOnConflict(table *catTable, oc *onConflict, alias *string, vw *viewWrite, ptypes *paramTypes) (*conflictPlan, error) {
	// The arbiters (upsert.md §2): the target's elements in order (ASC/DESC 42P10, the column 42703
	// or the expression's own errors, collation / operator class 42704), then the WHERE
	// index_predicate, which resolves like a partial-index predicate (subquery 0A000, $N 42P02,
	// aggregate 42803, window 42P20; no type or mutability check — PostgreSQL's), and only then the
	// index search (42P10). Through a view both are written in its columns (views.md §15.7).
	arbiters, err := db.resolveArbiters(table, vw, oc.Target, oc.IndexPredicate)
	if err != nil {
		return nil, err
	}
	if !oc.DoUpdate {
		return &conflictPlan{arbiters: arbiters, doUpdate: false}, nil
	}
	// DO UPDATE requires a target (spec/design/upsert.md §2) — PostgreSQL's message.
	if len(arbiters) == 0 {
		return nil, newError(SyntaxError,
			"ON CONFLICT DO UPDATE requires inference specification or constraint name")
	}
	// An exclusion constraint arbitrates DO NOTHING only (PostgreSQL's infer_arbiter_indexes).
	if arbiters[0].isExclusion {
		return nil, newError(WrongObjectType,
			"ON CONFLICT DO UPDATE not supported with exclusion constraints")
	}
	s := onConflictExcludedScope(db, table, vw, alias)
	// SET col = DEFAULT resolves the assigned-DEFAULT columns' expression defaults once, exactly as
	// standalone UPDATE does (constraints.md §2): a constant/no default becomes a constant node
	// (free), an expression default is evaluated per updated row through the statement meter and
	// RNG. An unknown column is left to the per-assignment 42703 below.
	var defaultExprs []*rExpr
	if slices.ContainsFunc(oc.Assignments, func(a assignment) bool { return a.IsDefault }) {
		need := make([]bool, len(table.Columns))
		for _, a := range oc.Assignments {
			if idx := table.ColumnIndex(a.Column); a.IsDefault && idx >= 0 {
				need[idx] = true
			}
		}
		var err error
		defaultExprs, err = db.resolveDefaultExprsFor(table, need, &paramTypes{})
		if err != nil {
			return nil, err
		}
	}
	plans := make([]assignPlan, 0, len(oc.Assignments))
	var generatedDefaults []int
	for _, a := range oc.Assignments {
		idx, err := assignedColumn(table, a)
		if err != nil {
			return nil, err
		}
		// A GENERATED ALWAYS identity column can only be set to DEFAULT (sequences.md §13.4): an
		// ordinary assignment is 428C9; the DEFAULT form advances the owned sequence through its
		// expression default.
		if c := table.Columns[idx].Identity; c != nil && *c == identityAlways && !a.IsDefault {
			return nil, newGeneratedAlwaysUpdate(a.Column)
		}
		// A stored generated column takes only DEFAULT, which assigns nothing
		// (generated-columns.md §3.2).
		if table.Columns[idx].Generated != nil && !a.IsDefault {
			return nil, generatedUpdateError(a.Column)
		}
		// Assigning a PRIMARY KEY member re-keys the existing row (upsert.md §5), the standalone
		// UPDATE rule carried onto the conflict path.
		for _, p := range plans {
			if p.idx == idx {
				return nil, newError(DuplicateColumn, "column "+a.Column+" assigned more than once")
			}
		}
		if slices.Contains(generatedDefaults, idx) {
			return nil, newError(DuplicateColumn, "column "+a.Column+" assigned more than once")
		}
		if table.Columns[idx].Generated != nil {
			generatedDefaults = append(generatedDefaults, idx)
			continue
		}
		col := table.Columns[idx]
		// A container (composite / range / array) column takes the standalone UPDATE container rule
		// (resolveContainerAssign) and is stored through coerceForStore (carried as colType); a
		// scalar column takes the scalar assignability gate.
		dp, err := db.columnDomainPlan(&col)
		if err != nil {
			return nil, err
		}
		plan := assignPlan{
			idx: idx, name: col.Name, typmod: columnTypmod(&col), notNull: col.NotNull, domain: dp,
		}
		colScalar, isScalar := col.Type.AsScalar()
		if isScalar {
			plan.target = colScalar
		} else {
			ct := resolveColType(col.Type, db.readSnap().types, db.readSnap().enums)
			plan.colType = &ct
		}
		switch {
		case a.IsDefault:
			plan.source = defaultExprs[idx]
			if plan.source == nil {
				plan.source = valueToRExpr(defaultOrNull(col))
			}
		case !isScalar:
			resolved, err := resolveContainerUpdate(s, col, a.Value, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			plan.source = resolved
		default:
			resolved, err := resolveScalarAssign(s, a.Value, colScalar, a.Column, ptypes)
			if err != nil {
				return nil, err
			}
			plan.source = resolved
		}
		plans = append(plans, plan)
	}
	var filter *rExpr
	if oc.Filter != nil {
		f, err := resolveBooleanFilter(s, oc.Filter, ptypes)
		if err != nil {
			return nil, err
		}
		filter = f
	}
	var generated []*rExpr
	if need := generatedRecomputeSet(table, assignedMask(len(table.Columns), plans)); need != nil {
		g, err := db.resolveGeneratedExprs(table, need, ptypes)
		if err != nil {
			return nil, err
		}
		generated = g
	}
	visibility, err := db.resolveConflictVisibility(table, vw)
	if err != nil {
		return nil, err
	}
	return &conflictPlan{arbiters: arbiters, doUpdate: true, assignments: plans, filter: filter, generated: generated, visibility: visibility}, nil
}

// arbiterExisting looks up the EXISTING (committed) conflicting row for an arbiter key
// (spec/design/upsert.md §3): always a committed row (an in-batch row sharing the arbiter key was
// caught earlier by the proposed-arbiter set). Returns (storageKey, row, found): the row's large values
// stay deferred, so an expression reads one through the evaluator's demand fault (unmetered) and DO
// UPDATE carries an unwritten one over in its stored form (large-values.md §15.2).
func (db *engine) arbiterExisting(dbScope *string, arb *arbiter, store *tableStore, table *catTable, ak []byte) ([]byte, storedRow, bool, error) {
	if arb.isPK {
		row, exists, err := store.Get(ak)
		if err != nil || !exists {
			return nil, nil, false, err
		}
		row, err = store.resolveInlineColumns(row)
		if err != nil {
			return nil, nil, false, err
		}
		return ak, row, true, nil
	}
	def := table.Indexes[arb.indexPos]
	istore := db.relationSnap(dbScope, table.Name).indexStore(def.Name)
	entries, err := istore.RangeEntries(uniqueProbeBound(ak))
	if err != nil {
		return nil, nil, false, err
	}
	if len(entries) == 0 {
		return nil, nil, false, nil
	}
	suffix := append([]byte(nil), entries[0].Key[len(ak):]...)
	row, exists, err := store.Get(suffix)
	if err != nil {
		return nil, nil, false, err
	}
	if !exists {
		return nil, nil, false, newError(DataCorrupted, "a unique-index entry points at a live row")
	}
	row, err = store.resolveInlineColumns(row)
	if err != nil {
		return nil, nil, false, err
	}
	return suffix, row, true, nil
}

// rowConflictsCommitted reports whether a candidate row conflicts with a COMMITTED row on the
// primary key or any unique index (the no-target DO NOTHING skip test — spec/design/upsert.md §2).
// NULLS DISTINCT: a unique tuple with any NULL component never conflicts.
func (db *engine) rowConflictsCommitted(dbScope *string, store *tableStore, table *catTable, pk []int, colls []*compiledCollation, rindexes []resolvedIndex, row storedRow) (bool, error) {
	if len(pk) > 0 {
		k, err := encodePkKey(store.colTypes, pk, colls, row)
		if err != nil {
			return false, err
		}
		if _, exists, err := store.Get(k); err != nil {
			return false, err
		} else if exists {
			return true, nil
		}
	}
	for i := range rindexes {
		rindex := &rindexes[i]
		if !rindex.Unique {
			continue
		}
		prefix, ok, err := db.indexPrefix(store.colTypes, colls, rindex, row)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		entries, err := db.relationSnap(dbScope, table.Name).indexStore(rindex.Name).RangeEntries(uniqueProbeBound(prefix))
		if err != nil {
			return false, err
		}
		if len(entries) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (db *engine) executeInsert(ins *insert, params []Value, ctx cteCtx) (outcome, error) {
	// A writable-CTE child names its own target database (spec/design/error-fields.md §12).
	target := ins.DB
	out, err := db.executeInsertCached(ins, params, ctx, nil, false)
	if err != nil {
		return out, db.stampDatabase(target, err)
	}
	return out, nil
}

func (db *engine) executeInsertCached(ins *insert, params []Value, ctx cteCtx, ic *insertStmtCache, allowCacheFill bool) (outcome, error) {
	original := ins
	// A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
	// checked by NAME before qualifier validation (the built-in resolves in every database).
	if err := checkCatalogRelWrite(ins.Table); err != nil {
		return outcome{}, err
	}
	// A write to a READ-ONLY host attachment is 25006 before any I/O — checked BEFORE the qualifier
	// existence gate so a read-only attachment refuses the write deterministically (attached-databases.md §4).
	if err := db.checkAttachmentWritable(ins.DB); err != nil {
		return outcome{}, err
	}
	// A write through an updatable view inserts into its base table (views.md §15); a view that is
	// not updatable is 55000. The retargeted copy is never cached.
	ins, vw, err := db.rewriteInsertTarget(ins)
	if err != nil {
		return outcome{}, err
	}
	if vw != nil {
		ic, allowCacheFill = nil, false
	}
	if err := db.checkTableQualifier(ins.DB, ins.Table); err != nil { // attached-databases.md §3
		return outcome{}, atTarget(err, ins.TablePos)
	}
	// ON CONFLICT into a host attachment is deferred (attached-databases.md §8).
	if ins.OnConflict != nil && isAttachmentScope(ins.DB) {
		return outcome{}, newError(FeatureNotSupported, "ON CONFLICT on an attached-database table is not supported yet")
	}
	// Slice 2 caches only a top-level plain VALUES disposition. Writable CTE children reach this
	// method without a cache slot; SELECT and ON CONFLICT retain the existing general path.
	if ins.Query == nil && ins.OnConflict == nil {
		return db.executeInsertValuesCached(ins, params, ctx, ic, allowCacheFill, vw)
	}
	// A SELECT source or ON CONFLICT clause is planned before the values are bound; a probe that read
	// one restarts the statement with the values visible (estimator.md §6.1).
	planning := db.beginPlanning()
	defer planning.end()
	restart := func(bound []Value) (outcome, error) {
		var out outcome
		err := db.restartPlanning(bound, func() (err error) {
			out, err = db.executeInsertCached(original, params, ctx, nil, false)
			return err
		})
		return out, err
	}
	table, ok := db.lkpTableScoped(ins.DB, ins.Table) // scope-aware temp-first (temp-tables.md §3)
	if !ok {
		return outcome{}, newError(UndefinedTable, "table does not exist: "+ins.Table).withPosition(int32(ins.TablePos))
	}
	// An INSERT through a view fills its columns from the view column defaults first (views.md
	// §16.1).
	if vw != nil && len(vw.defaultOverrides) > 0 {
		defaulted, derr := db.tableWithViewDefaults(table, vw, ins.Overriding)
		if derr != nil {
			return outcome{}, derr
		}
		table = defaulted
	}
	// Refuse the write if any of this table's collated keys are version-skewed (slice 2d): a
	// maintained B-tree would mix two orderings (collation.md §12, XX002).
	if err := db.ensureCollationsWritable(table.Columns); err != nil {
		return outcome{}, err
	}
	// The key members in key order — one for a single-column PK, several for a composite
	// (constraints.md §3), empty for a no-PK (rowid) table.
	pk := table.PKIndices()
	// The CHECK constraints, resolved once per statement in evaluation (name) order;
	// insertRows evaluates them per candidate row (constraints.md §4.4).
	checks, err := db.resolveChecks(table)
	if err != nil {
		return outcome{}, err
	}
	// The check-option checks of a write through a view (views.md §15.6), nearest the table first;
	// insertRows evaluates them per candidate row after its UNIQUE checks.
	viewChecks, err := db.resolveViewChecks(table, vw)
	if err != nil {
		return outcome{}, err
	}
	stmtRng := db.session.statementRng()

	// Resolve the optional column list once. provided[i] >= 0 means table column i takes that
	// value position in each row; -1 means column i is omitted (its default, else NULL). With no
	// list it is the identity over all columns. arity is how many values each row must carry (for
	// a SELECT source, how many columns it must project).
	n := len(table.Columns)
	provided := make([]int, n)
	arity := n
	if ins.Columns != nil {
		for i := range provided {
			provided[i] = -1
		}
		for p, name := range ins.Columns {
			idx := table.ColumnIndex(name)
			if idx < 0 {
				return outcome{}, newError(UndefinedColumn, fmt.Sprintf(
					"column %s of relation %s does not exist", name, table.Name,
				)).withPosition(srcPosOf(ins.ColumnPos, p))
			}
			if provided[idx] >= 0 {
				return outcome{}, newError(DuplicateColumn,
					"column "+table.Columns[idx].Name+" specified more than once")
			}
			provided[idx] = p
		}
		arity = len(ins.Columns)
	} else {
		for i := range provided {
			provided[i] = i
		}
	}

	// IDENTITY column handling (spec/design/sequences.md §13). OVERRIDING USER VALUE discards any
	// supplied value for every identity column and uses its sequence instead — modeled by treating
	// the column as omitted (provided[i] = -1, so its nextval default applies). Apply it before the
	// GENERATED ALWAYS gate below so a User-overridden ALWAYS column needs no further check.
	if ins.Overriding != nil && *ins.Overriding == overridingUser {
		for i, col := range table.Columns {
			if col.Identity != nil {
				provided[i] = -1
			}
		}
	}
	// The EXPRESSION default of each column this INSERT can default, resolved once per statement
	// (constraints.md §2); applied per omitted column / DEFAULT slot, sharing one per-statement
	// StmtRng. A default the statement cannot apply is not resolved, so its host function need not
	// be registered (spec/design/extensibility.md §7.1.1).
	defaultExprs, err := db.resolveDefaultExprsFor(table, insertDefaultNeeds(provided, ins.Rows), &paramTypes{})
	if err != nil {
		return outcome{}, err
	}
	// The GENERATED ALWAYS columns still explicitly targeted (and not OVERRIDING SYSTEM VALUE):
	// supplying a non-DEFAULT value to one is 428C9. Collected as (column ordinal, value position)
	// so the source branches can enforce it (VALUES per-row, SELECT up-front).
	type alwaysTarget struct{ col, pos int }
	// A stored generated column joins them whatever the OVERRIDING clause (generated-columns.md
	// §3.1); the list is in column order, PostgreSQL's rewrite order.
	var alwaysTargeted []alwaysTarget
	overrideSystem := ins.Overriding != nil && *ins.Overriding == overridingSystem
	for i, col := range table.Columns {
		if provided[i] < 0 {
			continue
		}
		if col.Generated != nil || (!overrideSystem && col.Identity != nil && *col.Identity == identityAlways) {
			alwaysTargeted = append(alwaysTargeted, alwaysTarget{col: i, pos: provided[i]})
		}
	}

	if ins.Query != nil {
		// GENERATED ALWAYS gate (sequences.md §13.3): a SELECT projection always supplies an
		// explicit value, so targeting an ALWAYS identity column without OVERRIDING SYSTEM VALUE is
		// 428C9 — raised up front (PG raises it at rewrite), firing even over a zero-row source.
		if len(alwaysTargeted) > 0 {
			return outcome{}, insertTargetedError(&table.Columns[alwaysTargeted[0].col])
		}
		// SELECT source (§24). Plan the source query, then resolve the RETURNING projection
		// (PostgreSQL's analysis order — both precede any execution), threading ONE paramTypes
		// so a $N shared by the source and the RETURNING list unifies statement-wide (api.md
		// §5). The source returns OWNED rows, so a self-insert (INSERT INTO t SELECT ... FROM
		// t) reads the pre-insert snapshot, then writes.
		// The source query (and the RETURNING sublinks) see the statement's CTE bindings
		// (writable-cte.md) — the move-rows idiom INSERTs a SELECT over a CTE buffer.
		// A set-operation source is planned by the same set-op planner as a top-level query
		// (grammar.md §24/§25); its unified column types are what the assignability gate below sees.
		ptypes := &paramTypes{}
		sized := withOutputWidth(*ins.Query, arity)
		// A bare $N select item that PostgreSQL leaves unknown is typed by its target column, as a
		// VALUES slot is (spec/design/api.md §5). Noted before planning, so a use elsewhere in the
		// query unifies with it.
		var targets []insertTarget
		for i, col := range table.Columns {
			if p := provided[i]; p >= 0 {
				targets = append(targets, insertTarget{pos: p, ty: resolveColType(col.Type, db.readSnap().types, db.readSnap().enums)})
			}
		}
		if err := ptypes.noteOutputs(sized, targets); err != nil {
			return outcome{}, err
		}
		ptypes.insertTargets = newInsertTargets(ins.Query, arity, targets)
		plan, err := db.planQuery(*ins.Query, nil, ctx.bindings, ptypes)
		if err != nil {
			return outcome{}, err
		}
		source := withOutputItems(*ins.Query, &plan)
		// A bare string literal that adapts to its string-native target column converts when the
		// statement is analyzed, as PostgreSQL's does: a malformed one raises its input error at the
		// literal before the source runs, even over a zero-row source (grammar.md §24).
		for i := range table.Columns {
			col := &table.Columns[i]
			p := provided[i]
			if p < 0 {
				continue
			}
			if e := col.Type.hostEntry(); e != nil && e.unavailable == "" {
				// A host column reads the literal by its type's input now, as a built-in
				// string-native column does (layout-classes.md §13.1).
				if e.selectLiteralAdapts() && outputColumnIsStringLiteral(source, p) {
					lit := outputColumnUnknownItem(source, p).Expr.Literal.Str
					if _, err := storeHost(TextValue(lit), e, false, col.Name, db.inputZone()); err != nil {
						return outcome{}, positionError(err, outputColumnLocation(source, p))
					}
				}
				continue
			}
			if _, ok := col.Type.AsScalar(); !ok || !stringLiteralAdaptsTo(col.Type.ScalarTy()) {
				continue
			}
			if !outputColumnIsStringLiteral(source, p) {
				continue
			}
			lit := outputColumnUnknownItem(source, p).Expr.Literal.Str
			if _, err := storeValue(TextValue(lit), col.Type.ScalarTy(), columnTypmod(col), false, col.Name, db.inputZone()); err != nil {
				return outcome{}, positionError(err, outputColumnLocation(source, p))
			}
		}
		var retNodes []*rExpr
		var retNames []string
		var retTypes []string
		if ins.Returning != nil {
			if retNodes, retNames, retTypes, err = db.resolveReturning(table, *ins.Returning, insertVersions(ins), ctx.bindings, ptypes, vw, ins.Alias); err != nil {
				return outcome{}, err
			}
		}
		var cplan *conflictPlan
		if ins.OnConflict != nil {
			if cplan, err = db.resolveOnConflict(table, ins.OnConflict, ins.Alias, vw, ptypes); err != nil {
				return outcome{}, err
			}
		}
		bound, err := db.bindPartParams(params, ptypes)
		if err != nil {
			return outcome{}, err
		}
		if planning.bind(bound) {
			return restart(bound)
		}
		store := db.writeStoreScoped(ins.DB, ins.Table)
		meter := db.session.newMeter()
		if err := db.foldUncorrelatedInPlan(&plan, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
		// Uncorrelated subqueries in the RETURNING list fold once (cost.md §3), reading the
		// pre-statement snapshot (grammar.md §32). They see the statement's CTE bindings
		// (writable-cte.md) via ctx.
		for _, node := range retNodes {
			if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
				return outcome{}, err
			}
		}
		if err := db.foldConflictPlan(cplan, bound, &meter.Accrued); err != nil {
			return outcome{}, err
		}
		// A check option's uncorrelated subqueries fold once too (views.md §15.6).
		if err := db.foldViewChecks(viewChecks, bound, ctx, meter); err != nil {
			return outcome{}, err
		}
		q, err := db.execQueryPlan(&plan, nil, bound, ctx)
		if err != nil {
			return outcome{}, err
		}
		// Arity: the SELECT's output column count must match the target — checked before any
		// row is produced, so it fires even when the source returns zero rows.
		if len(q.columnNames) != arity {
			noun := "columns"
			if arity == 1 {
				noun = "column"
			}
			return outcome{}, newError(SyntaxError, fmt.Sprintf(
				"INSERT into table %s has %d target %s but SELECT produces %d",
				table.Name, arity, noun, len(q.columnNames),
			))
		}
		// Type-assignability, the up-front PostgreSQL gate (§24): each projected column's TYPE
		// must be assignable to its target column. Fires even at zero rows (this is the difference
		// from per-row checking). The per-row storeValue in insertRows then still range-checks
		// values (22003) and enforces NOT NULL.
		var storeCasts []hostStoreCastAt
		for i, col := range table.Columns {
			if p := provided[i]; p >= 0 {
				// A container column takes a source column of exactly its own type (a numeric array one
				// whose elements assign), or an untyped NULL — the container assignment rule UPDATE and
				// an INSERT VALUES expression share
				// (array.md §6, ranges.md §1, composite.md §12). An anonymous record column (a
				// projected ROW(…)) is a source column, not a constructor whose fields could coerce —
				// PostgreSQL's "cannot cast type record to addr" (42846).
				// An enum column also takes a bare string literal, read by enum_in per row
				// (spec/design/enum.md §2).
				if col.Type.IsEnum() || col.Type.IsHost() {
					src := q.columnTypes[p]
					// A host source of another type stores through a registered assignment (or
					// implicit) cast (host-types.md §5.2), applied per row below.
					if c := hostStoreCast(db.hostRegistry(), src, resolvedTypeOfCol(col.Type, db.readSnap())); c != nil {
						storeCasts = append(storeCasts, hostStoreCastAt{pos: p, cast: c})
						continue
					}
					literal := src.kind == rtText && outputColumnIsStringLiteral(source, p)
					if e := col.Type.hostEntry(); e != nil && !e.selectLiteralAdapts() {
						literal = false
					}
					colRT := resolvedTypeOfCol(col.Type, db.readSnap())
					if src.kind != rtNull && !literal && !resolvedTypeEqual(src, colRT) && !inlineAssignable(src, colRT) {
						err := assignmentError(fmt.Sprintf(
							"column %s is of type %s but expression is of type %s",
							col.Name, col.Type.CanonicalName(), rtName(src),
						))
						if col.Type.IsHost() {
							// Located at the source column, as a built-in column's mismatch is
							// (layout-classes.md §13.1).
							return outcome{}, positionError(err, outputColumnLocation(source, p))
						}
						return outcome{}, err
					}
					continue
				}
				if col.Type.IsComposite() || col.Type.IsArray() || col.Type.IsRange() {
					src := q.columnTypes[p]
					if src.kind == rtComposite && !src.comp.named {
						return outcome{}, positionError(recordCastError(col.Type.CanonicalName(), ""),
							outputColumnLocation(source, p))
					}
					colRT := resolvedTypeOfCol(col.Type, db.readSnap())
					// A numeric array assigns element by element (containerAssignable).
					if src.kind != rtNull && !resolvedTypeEqual(src, colRT) && !(col.Type.IsArray() && containerAssignable(src, colRT)) {
						return outcome{}, assignmentError(fmt.Sprintf(
							"column %s is of type %s but expression is of type %s",
							col.Name, col.Type.CanonicalName(), rtName(src),
						))
					}
					continue
				}
				// A host source stores through a registered assignment (or implicit) cast
				// (host-types.md §5.2), applied per row below; the store then coerces it to the
				// column's type modifier.
				if c := hostStoreCast(db.hostRegistry(), q.columnTypes[p], resolvedTypeOf(col.Type.ScalarTy())); c != nil {
					storeCasts = append(storeCasts, hostStoreCastAt{pos: p, cast: c})
					continue
				}
				literalAdapts := q.columnTypes[p].kind == rtText &&
					stringLiteralAdaptsTo(col.Type.ScalarTy()) && outputColumnIsStringLiteral(source, p)
				if !assignableTo(q.columnTypes[p], col.Type.ScalarTy()) && !literalAdapts {
					return outcome{}, positionError(assignmentError(fmt.Sprintf(
						"column %s is of type %s but expression is of type %s",
						col.Name, col.Type.CanonicalName(), rtName(q.columnTypes[p]),
					)), outputColumnLocation(source, p))
				}
			}
		}
		// Cost = the embedded SELECT's accrued cost (§24) plus the disposition plan's
		// compression attempts for over-RECORD_MAX rows (value_compress, cost.md §3) plus the
		// RETURNING projection; storing the rows themselves stays unmetered. One meter keeps
		// one ceiling over the whole statement.
		meter.chargeNested(q.cost)
		if err := applyHostStoreCasts(db, storeCasts, q.rows, meter); err != nil {
			return outcome{}, err
		}
		affected, returned, err := db.runInsertRows(table, store, ins.DB, pk, checks, viewChecks, defaultExprs, stmtRng, provided, q.rows, cplan, retNodes, bound, ctx, meter)
		if err != nil {
			return outcome{}, err
		}
		if affected > 0 {
			db.markEstimatorMutation(ins.DB, ins.Table)
		}
		return dmlOutcome(retNames, retTypes, returned, affected, meter.Accrued), nil
	}

	// VALUES source. A $N in a VALUES slot is typed as its TARGET COLUMN's type. Collect those
	// types across every row (a $N reused under two columns unifies; spec/design/api.md §5), then
	// bind the supplied values up front so a bad bind fails before any row is stored.
	ptypes := &paramTypes{}
	exprs := make(valueExprs, 0, len(ins.Rows))
	for _, values := range ins.Rows {
		if len(values) != arity {
			expected := "columns are"
			if ins.Columns != nil {
				expected = "target columns are"
			}
			return outcome{}, newError(SyntaxError, fmt.Sprintf(
				"INSERT row has %d values but %d %s expected for table %s",
				len(values), arity, expected, table.Name,
			))
		}
		for i, col := range table.Columns {
			if p := provided[i]; p >= 0 && p < len(values) {
				// A top-level $N takes its column's type, a scalar or a container (api.md §5).
				if iv := values[p]; iv.IsParam {
					ct := resolveColType(col.Type, db.readSnap().types, db.readSnap().enums)
					if err := ptypes.noteCol(int(iv.Param)-1, &ct); err != nil {
						return outcome{}, err
					}
				}
			}
		}
		hostLiteralSlots(db.hostRegistry(), values, table.Columns, provided)
		rowExprs, err := db.resolveInsertRowExprs(values, table.Columns, provided, ctx.bindings, ptypes)
		if err != nil {
			return outcome{}, err
		}
		exprs = append(exprs, rowExprs)
	}
	// GENERATED ALWAYS gate (sequences.md §13.3): an explicit (non-DEFAULT) value targeting an
	// ALWAYS identity column without OVERRIDING SYSTEM VALUE is 428C9. Statement-level — fires
	// before any row is materialized; an all-DEFAULT column is fine. Arity is validated above, so
	// values[pos] is in range.
	for _, at := range alwaysTargeted {
		nonDefault := false
		for _, values := range ins.Rows {
			if !values[at.pos].IsDefault {
				nonDefault = true
				break
			}
		}
		if nonDefault {
			return outcome{}, insertTargetedError(&table.Columns[at.col])
		}
	}
	// Resolve the RETURNING projection after the source (PostgreSQL's analysis order) and
	// before binding/execution — a 42703 here beats a would-be 23505 (grammar.md §32).
	var retNodes []*rExpr
	var retNames []string
	var retTypes []string
	if ins.Returning != nil {
		var rerr error
		if retNodes, retNames, retTypes, rerr = db.resolveReturning(table, *ins.Returning, insertVersions(ins), ctx.bindings, ptypes, vw, ins.Alias); rerr != nil {
			return outcome{}, rerr
		}
	}
	var cplan *conflictPlan
	if ins.OnConflict != nil {
		var cerr error
		if cplan, cerr = db.resolveOnConflict(table, ins.OnConflict, ins.Alias, vw, ptypes); cerr != nil {
			return outcome{}, cerr
		}
	}
	bound, err := db.bindPartParams(params, ptypes)
	if err != nil {
		return outcome{}, err
	}
	if planning.bind(bound) {
		return restart(bound)
	}
	store := db.writeStoreScoped(ins.DB, ins.Table)

	// INSERT ... VALUES reads no rows; with only literal values and constant defaults it
	// evaluates no expression tree (leaves), so a plain fully-inline insert still costs zero. An
	// EXPRESSION default (DEFAULT uuidv7()) evaluates a tree per application — operator_eval per
	// node — the documented exception (constraints.md §2, like CHECK). Other metered work: the
	// disposition plan's compression attempts for over-RECORD_MAX rows (value_compress) and the
	// RETURNING projection. The meter is created here (before materialization) so a
	// DEFAULT-keyword expression default charges it too.
	meter := db.session.newMeter()
	// Uncorrelated subqueries in VALUES expression slots fold once, before any row is materialized
	// (cost.md §3) — a VALUES slot has no outer row to correlate with.
	if err := db.foldValueExprs(exprs, bound, ctx, meter); err != nil {
		return outcome{}, err
	}

	// Materialize each row into its value-position-indexed candidates (length arity, checked
	// above) resolving each slot: a literal, a bound $N, or a DEFAULT keyword → that column's
	// default (a constant, or its expression evaluated for this row through the shared stmtRng).
	// The shared insertRows then builds the declaration-order row and applies OMITTED defaults.
	useSingle := singleValuesInsertEligible(len(ins.Rows), cplan != nil)
	var singleValues []Value
	rowCap := len(ins.Rows)
	if useSingle {
		rowCap = 0
	}
	rows := make([][]Value, 0, rowCap)
	for r, values := range ins.Rows {
		rv := make([]Value, arity)
		for i, col := range table.Columns {
			if p := provided[i]; p >= 0 {
				iv := values[p]
				if iv.IsDefault {
					// DEFAULT at the top level → the column's default (constant or per-row expression).
					dv, err := db.evalDefault(col, defaultExprs[i], stmtRng, meter)
					if err != nil {
						return outcome{}, err
					}
					rv[p] = dv
				} else if iv.IsExpr {
					// A general expression → its resolved tree, evaluated for this row (metered);
					// insertRows then store-coerces the value.
					ev, err := db.evalValueExpr(exprs[r][p], bound, stmtRng, ctx, meter)
					if err != nil {
						return outcome{}, err
					}
					rv[p] = ev
				} else if ct := store.colTypes[i]; ct.Elem == nil && ct.RangeElem == nil && !ct.Composite &&
					!iv.IsParam && !iv.IsArray && !iv.IsRow &&
					iv.Lit.Kind == literalText && ct.Host.clockSpecial(iv.Lit.Str) {
					// A date-special string in a VALUES slot is LITERAL adaptation (date.md §6):
					// 'epoch' is the constant 1970-01-01, and a clock-relative word
					// ('today'/'now'/…) names the statement-clock day in the session zone,
					// computed here through the shared stmtRng — never a stored constant. An
					// ordinary date string takes the normal materialize path (parse to a value);
					// non-literal text DATA (INSERT … SELECT, a $N bind) stays strict — the
					// specials are literal/cast syntax, not an assignment coercion.
					off, epoch, _ := dateClockSpecial(iv.Lit.Str)
					if epoch {
						rv[p] = DateValue(0)
					} else {
						dv, err := dateClockValue(db, stmtRng, meter, int64(off))
						if err != nil {
							return outcome{}, err
						}
						rv[p] = dv
					}
				} else {
					// A ROW(...) / literal / $N slot is materialized against the column's resolved type
					// (composite-aware — spec/design/composite.md §1/§4).
					mv, err := materializeInsertValue(iv, store.colTypes[i], bound, db.inputZone())
					if err != nil {
						return outcome{}, locateLit(iv, assignmentHint(err))
					}
					rv[p] = mv
				}
			}
		}
		if useSingle {
			singleValues = rv
		} else {
			rows = append(rows, rv)
		}
	}
	// Uncorrelated subqueries in the RETURNING list fold once (cost.md §3), reading the
	// pre-statement snapshot (grammar.md §32). They see the statement's CTE bindings via ctx.
	for _, node := range retNodes {
		if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	if err := db.foldConflictPlan(cplan, bound, &meter.Accrued); err != nil {
		return outcome{}, err
	}
	if err := db.foldViewChecks(viewChecks, bound, ctx, meter); err != nil {
		return outcome{}, err
	}
	var affected int64
	var returned [][]Value
	if useSingle {
		returned, err = db.insertOne(table, store, ins.DB, pk, checks, viewChecks, defaultExprs, nil, nil, stmtRng, provided, singleValues, retNodes, bound, ctx, meter)
		affected = 1
	} else {
		affected, returned, err = db.runInsertRows(table, store, ins.DB, pk, checks, viewChecks, defaultExprs, stmtRng, provided, rows, cplan, retNodes, bound, ctx, meter)
	}
	if err != nil {
		return outcome{}, locateValueSlot(ins.Rows, err)
	}
	if affected > 0 {
		db.markEstimatorMutation(ins.DB, ins.Table)
	}
	return dmlOutcome(retNames, retTypes, returned, affected, meter.Accrued), nil
}

// hostLiteralSlots makes each literal slot that targets a host-type column, other than a string
// literal (the type's input reads it) or NULL, a general-expression slot when the registry stores a
// non-host value into that type: the literal then types as it does in any expression and stores
// through a registered assignment or implicit cast, as the same value from INSERT … SELECT does
// (host-types.md §5.2). Without such a cast the slot stays a literal, stored as a built-in column
// stores one (layout-classes.md §13.1). Idempotent, so a re-planned statement is unchanged by it.
func hostLiteralSlots(reg *hostRegistry, values []insertValue, columns []catColumn, provided []int) {
	for i, col := range columns {
		p := provided[i]
		if p < 0 || p >= len(values) || !col.Type.IsHost() {
			continue
		}
		if e := col.Type.hostEntry(); e == nil || !reg.storesNonHostInto(e) {
			continue
		}
		iv := &values[p]
		if iv.IsDefault || iv.IsParam || iv.IsRow || iv.IsArray || iv.IsExpr ||
			iv.Lit.Kind == literalNull || iv.Lit.Kind == literalText {
			continue
		}
		lit := iv.Lit
		iv.IsExpr = true
		iv.Expr = &exprNode{Kind: exprLiteral, Literal: &lit, Pos: iv.LitPos}
	}
}

// valueExprs is the resolved general-expression slots of an INSERT VALUES list
// (spec/design/grammar.md §16), indexed [row][value position]. A row with no expression slot holds
// nil, so a literal-only list allocates nothing per row.
type valueExprs [][]*rExpr

// resolveInsertRowExprs resolves one VALUES row's general-expression slots (spec/design/grammar.md
// §16), in value position order, against a column-less scope that admits subqueries and sees the
// statement's CTE bindings. Each expression takes its target column's type as the literal hint and
// must be storable there: a scalar column requires an assignable type (42804, the INSERT … SELECT
// gate); a range/array/composite column shares UPDATE's container rule (a ROW(…) coerces
// field-by-field to a composite column's type — composite.md §12). A slot
// discarded by OVERRIDING USER VALUE is not resolved. Returns nil for a row with no expression slot.
func (db *engine) resolveInsertRowExprs(values []insertValue, columns []catColumn, provided []int, ctes []*cteBinding, ptypes *paramTypes) ([]*rExpr, error) {
	if !slices.ContainsFunc(values, func(v insertValue) bool { return v.IsExpr }) {
		return nil, nil
	}
	s := emptyScope(db)
	s.allowSubquery = true
	s.ctes = ctes
	columnAt := make([]int, len(values))
	for p := range columnAt {
		columnAt[p] = -1
	}
	for i, p := range provided {
		if p >= 0 {
			columnAt[p] = i
		}
	}
	out := make([]*rExpr, len(values))
	for p, v := range values {
		if !v.IsExpr || columnAt[p] < 0 {
			continue
		}
		col := columns[columnAt[p]]
		var node *rExpr
		switch {
		case col.Type.IsRange() || col.Type.IsArray() || col.Type.IsComposite() || col.Type.IsEnum() || col.Type.IsHost():
			n, err := resolveContainerAssign(s, col, *v.Expr, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			node = n
		default:
			target := col.Type.ScalarTy()
			n, ty, err := resolve(s, *v.Expr, &target, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			if n, ty, err = narrowAssignedConst(n, ty, target, *v.Expr); err != nil {
				return nil, err
			}
			// A host value stores through a registered assignment or implicit cast (host-types.md
			// §5.2).
			n, ty, _ = hostAssignToScalar(s, n, ty, target, ptypes)
			if !assignableTo(ty, target) {
				return nil, positionError(assignmentError(fmt.Sprintf(
					"column %s is of type %s but expression is of type %s",
					col.Name, col.Type.CanonicalName(), rtName(ty),
				)), exprLocation(*v.Expr))
			}
			// A VALUES slot folds like any other expression (planner.md §3.7).
			node = foldConstants(s, n)
		}
		out[p] = node
	}
	return out, nil
}

// foldValueExprs folds the uncorrelated subqueries of every resolved VALUES expression once, in
// row-major value-position order (cost.md §3). A VALUES slot has no outer row, so every subquery
// folds.
func (db *engine) foldValueExprs(exprs valueExprs, bound []Value, ctx cteCtx, meter *costMeter) error {
	for _, row := range exprs {
		for _, node := range row {
			if node == nil {
				continue
			}
			if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
				return err
			}
		}
	}
	return nil
}

// evalValueExpr evaluates one resolved VALUES expression slot for its row: a ceiling guard, then
// the metered tree over the empty row (cost.md §3, like an expression default).
func (db *engine) evalValueExpr(node *rExpr, params []Value, rng *stmtRng, ctes cteCtx, meter *costMeter) (Value, error) {
	if node == nil {
		panic("every VALUES expression slot is resolved before materialization")
	}
	if err := meter.Checkpoint(); err != nil {
		return Value{}, err
	}
	env := &evalEnv{exec: db, params: params, rng: rng, ctes: ctes}
	return node.eval(nil, env, meter)
}

// executeInsertValuesCached resolves or reuses the immutable part of a plain INSERT ... VALUES,
// then performs all per-execution binding, gates, default/constraint/index/RETURNING evaluation and
// writes against the current working snapshot. Planning is unmetered; the execution below is the
// same one-row/batch path used before the cache existed.
func (db *engine) executeInsertValuesCached(ins *insert, params []Value, ctx cteCtx, ic *insertStmtCache, allowCacheFill bool, vw *viewWrite) (outcome, error) {
	if ic != nil {
		if cached := ic.p.Load(); cached != nil && db.insertTargetSignatureMatches(ins.DB, cached.sig) {
			if err := db.ensureCollationsWritable(cached.plan.table.Columns); err != nil {
				return outcome{}, err
			}
			bound, err := db.bindInsertValuesParams(params, cached.plan)
			if err != nil {
				return outcome{}, err
			}
			return db.executeInsertValuesPlan(ins, bound, ctx, cached.plan, false)
		}
	}

	// A value slot's subquery is planned during resolution, so a miss opens a plan→bind boundary
	// (estimator.md §6.1): a probe that read a parameter's value restarts the statement with the
	// values visible. A plan with no subquery is cacheable and reads no value, so it leaves the
	// boundary before executing.
	planning := db.beginPlanning()
	defer planning.end()
	plan, err := db.resolveInsertValuesPlan(ins, ctx, vw)
	if err != nil {
		return outcome{}, err
	}
	bound, err := db.bindInsertValuesParams(params, plan)
	if err != nil {
		return outcome{}, err
	}
	if !plan.cacheable {
		if planning.bind(bound) {
			var out outcome
			err := db.restartPlanning(bound, func() (err error) {
				out, err = db.executeInsertValuesCached(ins, params, ctx, nil, false, vw)
				return err
			})
			return out, err
		}
	} else {
		planning.end()
	}
	sig, hasSig := db.insertTargetSignature(ins.DB, ins.Table)
	out, err := db.executeInsertValuesPlan(ins, bound, ctx, plan, !plan.cacheable)
	if err != nil {
		return outcome{}, err
	}
	committedSig, committedOK := db.committedInsertTargetSignature(ins.DB, ins.Table)
	if ic != nil && allowCacheFill && hasSig && committedOK && plan.cacheable &&
		sig.core == committedSig.core && sig.database == committedSig.database &&
		sig.catGen == committedSig.catGen && sig.table == committedSig.table {
		ic.p.Store(&insertCache{sig: committedSig, plan: plan})
	}
	return out, nil
}

func (db *engine) resolveInsertValuesPlan(ins *insert, ctx cteCtx, vw *viewWrite) (*insertValuesPlan, error) {
	table, ok := db.lkpTableScoped(ins.DB, ins.Table)
	if !ok {
		return nil, newError(UndefinedTable, "table does not exist: "+ins.Table).withPosition(int32(ins.TablePos))
	}
	// An INSERT through a view fills its columns from the view column defaults first (views.md
	// §16.1).
	if vw != nil && len(vw.defaultOverrides) > 0 {
		defaulted, err := db.tableWithViewDefaults(table, vw, ins.Overriding)
		if err != nil {
			return nil, err
		}
		table = defaulted
	}
	if err := db.ensureCollationsWritable(table.Columns); err != nil {
		return nil, err
	}
	store := db.lkpStoreScoped(ins.DB, ins.Table)
	ptypes := &paramTypes{}
	checks, err := db.resolveChecksWithParams(table, ptypes)
	if err != nil {
		return nil, err
	}
	// The check-option checks of a write through a view (views.md §15.6). A plan with any is never
	// cached (a write through a view bypasses the cache), so they fold in place per execution.
	viewChecks, err := db.resolveViewChecks(table, vw)
	if err != nil {
		return nil, err
	}

	n := len(table.Columns)
	provided := make([]int, n)
	arity := n
	if ins.Columns != nil {
		for i := range provided {
			provided[i] = -1
		}
		for p, name := range ins.Columns {
			idx := table.ColumnIndex(name)
			if idx < 0 {
				return nil, newError(UndefinedColumn, fmt.Sprintf(
					"column %s of relation %s does not exist", name, table.Name,
				)).withPosition(srcPosOf(ins.ColumnPos, p))
			}
			if provided[idx] >= 0 {
				return nil, newError(DuplicateColumn,
					"column "+table.Columns[idx].Name+" specified more than once")
			}
			provided[idx] = p
		}
		arity = len(ins.Columns)
	} else {
		for i := range provided {
			provided[i] = i
		}
	}

	if ins.Overriding != nil && *ins.Overriding == overridingUser {
		for i, col := range table.Columns {
			if col.Identity != nil {
				provided[i] = -1
			}
		}
	}
	// Only the defaults this INSERT can apply (spec/design/extensibility.md §7.1.1), then the indexes —
	// the same check → default → index resolution order executeInsertCached follows.
	defaultExprs, err := db.resolveDefaultExprsFor(table, insertDefaultNeeds(provided, ins.Rows), ptypes)
	if err != nil {
		return nil, err
	}
	rindexes, err := db.resolveTableIndexesWithParams(table, ptypes)
	if err != nil {
		return nil, err
	}
	var alwaysTargeted []insertAlwaysTarget
	overrideSystem := ins.Overriding != nil && *ins.Overriding == overridingSystem
	for i, col := range table.Columns {
		if provided[i] < 0 {
			continue
		}
		if col.Generated != nil || (!overrideSystem && col.Identity != nil && *col.Identity == identityAlways) {
			alwaysTargeted = append(alwaysTargeted, insertAlwaysTarget{col: i, pos: provided[i]})
		}
	}

	exprs := make(valueExprs, 0, len(ins.Rows))
	for _, values := range ins.Rows {
		if len(values) != arity {
			expected := "columns are"
			if ins.Columns != nil {
				expected = "target columns are"
			}
			return nil, newError(SyntaxError, fmt.Sprintf(
				"INSERT row has %d values but %d %s expected for table %s",
				len(values), arity, expected, table.Name,
			))
		}
		for i, col := range table.Columns {
			if p := provided[i]; p >= 0 {
				// A top-level $N takes its column's type, a scalar or a container (api.md §5).
				if iv := values[p]; iv.IsParam {
					ct := resolveColType(col.Type, db.readSnap().types, db.readSnap().enums)
					if err := ptypes.noteCol(int(iv.Param)-1, &ct); err != nil {
						return nil, err
					}
				}
			}
		}
		hostLiteralSlots(db.hostRegistry(), values, table.Columns, provided)
		rowExprs, err := db.resolveInsertRowExprs(values, table.Columns, provided, ctx.bindings, ptypes)
		if err != nil {
			return nil, err
		}
		exprs = append(exprs, rowExprs)
	}
	for _, at := range alwaysTargeted {
		for _, values := range ins.Rows {
			if !values[at.pos].IsDefault {
				return nil, insertTargetedError(&table.Columns[at.col])
			}
		}
	}

	var retNodes []*rExpr
	var retNames []string
	var retTypes []string
	if ins.Returning != nil {
		if retNodes, retNames, retTypes, err = db.resolveReturning(table, *ins.Returning, insertVersions(ins), ctx.bindings, ptypes, vw, ins.Alias); err != nil {
			return nil, err
		}
	}
	var ptys []colType
	var partTypes *paramTypes
	if db.stmtParams != nil {
		partTypes = ptypes
	} else if ptys, err = ptypes.finalize(); err != nil {
		return nil, err
	}
	return &insertValuesPlan{
		partTypes:      partTypes,
		table:          table,
		colTypes:       append([]colType(nil), store.colTypes...),
		pk:             table.PKIndices(),
		checks:         checks,
		viewChecks:     viewChecks,
		defaultExprs:   defaultExprs,
		rindexes:       rindexes,
		colls:          db.columnCollations(table.Columns),
		provided:       provided,
		arity:          arity,
		valueExprs:     exprs,
		retNodes:       retNodes,
		retNames:       retNames,
		retTypes:       retTypes,
		ptys:           ptys,
		cacheable:      !ptypes.uncacheable,
		alwaysTargeted: alwaysTargeted,
	}, nil
}

// bindInsertValuesParams binds a VALUES plan's parameters — through the statement-wide state for a
// part of a WITH with data-modifying parts.
func (db *engine) bindInsertValuesParams(params []Value, plan *insertValuesPlan) ([]Value, error) {
	bound, ok, err := db.stmtParams.take(plan.partTypes)
	if !ok {
		bound, err = bindParams(params, plan.ptys, db.inputZone())
	}
	return bound, err
}

// fold is set for an uncacheable plan, which this execution alone uses: its VALUES expression slots
// (before materialization) and RETURNING list (after it) fold their uncorrelated subqueries in place
// against this execution's params (a cacheable plan has no subquery to fold).
func (db *engine) executeInsertValuesPlan(ins *insert, bound []Value, ctx cteCtx, plan *insertValuesPlan, fold bool) (outcome, error) {
	store := db.writeStoreScoped(ins.DB, ins.Table)
	stmtRng := db.session.statementRng()
	meter := db.session.newMeter()
	if fold {
		if err := db.foldValueExprs(plan.valueExprs, bound, ctx, meter); err != nil {
			return outcome{}, err
		}
	}
	useSingle := len(ins.Rows) == 1
	var singleValues []Value
	rowCap := len(ins.Rows)
	if useSingle {
		rowCap = 0
	}
	rows := make([][]Value, 0, rowCap)
	for r, values := range ins.Rows {
		rv := make([]Value, plan.arity)
		for i, col := range plan.table.Columns {
			if p := plan.provided[i]; p >= 0 {
				iv := values[p]
				if iv.IsDefault {
					dv, err := db.evalDefault(col, plan.defaultExprs[i], stmtRng, meter)
					if err != nil {
						return outcome{}, err
					}
					rv[p] = dv
				} else if iv.IsExpr {
					ev, err := db.evalValueExpr(plan.valueExprs[r][p], bound, stmtRng, ctx, meter)
					if err != nil {
						return outcome{}, err
					}
					rv[p] = ev
				} else if ct := plan.colTypes[i]; ct.Elem == nil && ct.RangeElem == nil && !ct.Composite &&
					!iv.IsParam && !iv.IsArray && !iv.IsRow &&
					iv.Lit.Kind == literalText && ct.Host.clockSpecial(iv.Lit.Str) {
					off, epoch, _ := dateClockSpecial(iv.Lit.Str)
					if epoch {
						rv[p] = DateValue(0)
					} else {
						dv, err := dateClockValue(db, stmtRng, meter, int64(off))
						if err != nil {
							return outcome{}, err
						}
						rv[p] = dv
					}
				} else {
					mv, err := materializeInsertValue(iv, plan.colTypes[i], bound, db.inputZone())
					if err != nil {
						return outcome{}, locateLit(iv, assignmentHint(err))
					}
					rv[p] = mv
				}
			}
		}
		if useSingle {
			singleValues = rv
		} else {
			rows = append(rows, rv)
		}
	}
	// The RETURNING list folds after the rows are materialized (PostgreSQL's order: a VALUES
	// expression error precedes a RETURNING subquery's), reading the pre-statement snapshot.
	if fold {
		for _, node := range plan.retNodes {
			if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
				return outcome{}, err
			}
		}
	}
	// A check option's uncorrelated subqueries fold once too (views.md §15.6).
	if err := db.foldViewChecks(plan.viewChecks, bound, ctx, meter); err != nil {
		return outcome{}, err
	}
	var affected int64
	var returned [][]Value
	var err error
	if useSingle {
		returned, err = db.insertOne(plan.table, store, ins.DB, plan.pk, plan.checks, plan.viewChecks, plan.defaultExprs,
			plan.rindexes, plan.colls, stmtRng, plan.provided, singleValues, plan.retNodes, bound, ctx, meter)
		affected = 1
	} else {
		returned, err = db.insertRows(plan.table, store, ins.DB, plan.pk, plan.checks, plan.viewChecks, plan.defaultExprs,
			plan.rindexes, plan.colls, stmtRng, plan.provided, rows, plan.retNodes, bound, ctx, meter)
		affected = int64(len(rows))
	}
	if err != nil {
		return outcome{}, locateValueSlot(ins.Rows, err)
	}
	if affected > 0 {
		db.markEstimatorMutation(ins.DB, ins.Table)
	}
	return dmlOutcome(plan.retNames, plan.retTypes, returned, affected, meter.Accrued), nil
}

// insertRows runs phase 1 + phase 2 of an INSERT, shared by the VALUES and SELECT sources. Each
// element of rows is one row's candidate values indexed by VALUE POSITION p (length arity); the
// declaration-order stored row is built via provided (an omitted column takes its default else
// NULL) and each value is type-coerced + range-checked by storeValue (23502 / 22003 / 22P02 /
// 42804). The storage key is computed and checked for a duplicate (23505 — within this batch via
// seenKeys AND against the store) BEFORE any row is written; only once every row validates are
// they all inserted (phase 2), allocating a fresh monotonic rowid in row order for a no-PK table.
// A failure during staging discards the private changes, including rowid allocations.
//
// returning is the resolved RETURNING projection (grammar.md §32), evaluated over the
// validated rows after every check passes and BEFORE phase 2 writes — so its subqueries
// observe the pre-statement snapshot and a ceiling abort stays all-or-nothing; params feeds
// its $Ns. Returns the projected output rows, nil without a clause.
func (db *engine) insertRows(table *catTable, store *tableStore, dbScope *string, pk []int, checks []namedCheck, viewChecks []viewCheck, defaultExprs []*rExpr, rindexes []resolvedIndex, colls []*compiledCollation, rng *stmtRng, provided []int, rows [][]Value, returning []*rExpr, params []Value, ctes cteCtx, meter *costMeter) ([][]Value, error) {
	// The eval env for phase-1 index-expression evaluation (index eval is unmetered; params/CTEs
	// are empty — an index expression cannot reference them). The per-statement rng is shared with
	// the CHECK / default evaluation.
	idxEnv := &evalEnv{exec: db, rng: rng}
	type preparedRow struct {
		key []byte // nil for a no-PK table (rowid allocated in phase 2)
		row storedRow
		// prefixes are the row's per-index entry keys WITHOUT the storage-key suffix (one sub-slice
		// per index, rindexes order), computed with the eval env in phase 1 (so an expression-key
		// eval error aborts before any write). Phase 2 appends the row's final storage key (the
		// rowid, allocated there) to each — entry = prefix ‖ key is byte-identical to building it
		// with the key directly (the suffix is always the tail — indexes.md §3).
		prefixes [][][]byte
	}
	prepared := make([]preparedRow, 0, len(rows))
	seenKeys := make(map[string]struct{})
	// Per UNIQUE index (catalog/name order), the prefixes earlier rows of this batch
	// claimed — an in-batch duplicate traps 23505 like a stored one (indexes.md §8).
	var uniq []*resolvedIndex
	for i := range rindexes {
		if rindexes[i].Unique {
			uniq = append(uniq, &rindexes[i])
		}
	}
	seenPrefixes := make([]map[string]struct{}, len(uniq))
	for i := range seenPrefixes {
		seenPrefixes[i] = make(map[string]struct{})
	}
	var cunits int64
	for r, values := range rows {
		row, err := db.buildInsertRow(table, store.colTypes, provided, values, defaultExprs, rng, meter)
		if err != nil {
			return nil, atRow(err, r)
		}

		// CHECK constraints, in name order, on the fully-coerced candidate row — after NOT
		// NULL (storeValue above), before the key/duplicate check (PG's per-row order,
		// constraints.md §4.4). TRUE and NULL pass; the first FALSE aborts the whole
		// statement (two-phase — nothing has been written). Evaluation is metered
		// expression work (operator_eval), so guard the ceiling per checked row. The
		// per-statement rng is shared with the default evaluation above (one StmtRng).
		if len(checks) > 0 {
			if err := meter.Step(); err != nil {
				return nil, err
			}
			env := &evalEnv{exec: db, rng: rng}
			if err := evalChecks(checks, table.Name, row, env, meter); err != nil {
				return nil, err
			}
		}

		var key []byte
		if len(pk) > 0 {
			// The composite key is the concatenation of the members' bare encodings in key
			// order (encoding.md §2.3 — encodePkKey); a single-column key is the one-member
			// case of the same rule.
			k, err := encodePkKey(store.colTypes, pk, colls, row)
			if err != nil {
				return nil, err
			}
			key = k
			// The PK's 23505 reports PostgreSQL's derived auto-name for the PK index,
			// `<table>_pkey` — jed persists/reserves no such relation (constraints.md §5.4).
			if _, dup := seenKeys[string(key)]; dup {
				return nil, newUniqueViolation(table.Name, pkeyName(table.Name)).
					withDetail(db.pkDetail(table.Name, table.Columns, pk, row, detailExists))
			}
			// The duplicate probe reads the pin (readSnap) — under the writable-CTE read pin
			// (writable-cte.md §2) it sees the PRE-statement table, not an earlier sub-statement's
			// staged rows; a cross-sub-statement key collision is caught in phase 2 below instead.
			// readSnap == working for an ordinary INSERT, so this is unchanged there.
			if _, exists, err := db.lkpStoreScoped(dbScope, table.Name).Get(key); err != nil {
				return nil, err
			} else if exists {
				return nil, newUniqueViolation(table.Name, pkeyName(table.Name)).
					withDetail(db.pkDetail(table.Name, table.Columns, pk, row, detailExists))
			}
			seenKeys[string(key)] = struct{}{}
		}
		// UNIQUE-index probes (indexes.md §8), AFTER the primary-key duplicate check (PG
		// reports the PK first when both are violated — probed): per unique index in
		// catalog (name) order, a fully-non-NULL key tuple (its slot prefix) must match no
		// existing entry and no earlier row of this batch. Unmetered validation, like the
		// PK duplicate check (cost.md §3).
		for u, rindex := range uniq {
			prefix, ok, err := indexPrefixKey(store.colTypes, colls, rindex, row, idxEnv)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			istore := db.relationSnap(dbScope, table.Name).indexStore(rindex.Name)
			stored, err := istore.RangeEntries(uniqueProbeBound(prefix))
			if err != nil {
				return nil, err
			}
			if _, dup := seenPrefixes[u][string(prefix)]; dup || len(stored) > 0 {
				return nil, newUniqueViolation(table.Name, rindex.Name).
					withDetail(db.indexDetailByName(table, rindex, row, detailExists))
			}
			seenPrefixes[u][string(prefix)] = struct{}{}
		}
		// Meter the row's disposition-plan compression attempts (value_compress, cost.md §3).
		// For a no-PK table the synthetic rowid is allocated in phase 2; only the key LENGTH
		// feeds the plan, so an 8-byte placeholder stands in deterministically.
		kb := key
		if kb == nil {
			kb = make([]byte, 8)
		}
		cunits += int64(store.WriteCompressUnits(kb, row))
		// Compute this row's per-index entry keys WITHOUT the suffix (phase 1 — evaluates every
		// expression key, so an eval error aborts here before any write; unmetered). Phase 2
		// appends the final storage key.
		rowPrefixes := make([][][]byte, len(rindexes))
		for k := range rindexes {
			eks, err := indexEntryKeys(table.Columns, store.colTypes, colls, &rindexes[k], nil, row, idxEnv)
			if err != nil {
				return nil, err
			}
			rowPrefixes[k] = eks
		}
		// The check option (views.md §15.6), after the row's own NOT NULL / CHECK / PK / UNIQUE
		// checks and its index keys, before the batch EXCLUDE and FOREIGN KEY passes.
		if len(viewChecks) > 0 {
			if err := evalViewChecks(viewChecks, row, &evalEnv{exec: db, rng: rng}, meter); err != nil {
				return nil, err
			}
		}
		meter.Charge(costs.RowWrite)
		if err := meter.Checkpoint(); err != nil {
			return nil, err
		}
		prepared = append(prepared, preparedRow{key: key, row: row, prefixes: rowPrefixes})
	}

	// EXCLUDE constraints (spec/design/gist.md §7), before FK existence (PostgreSQL checks an
	// exclusion constraint as each row is inserted, a foreign key at the end of the statement, so
	// 23P01 wins over 23503; constraints.md §7) — a batch pass over the
	// statement's END STATE: each new row must conflict with no STORED row (probe the backing GiST
	// tree, whose leaf recheck is the full (expr_i op_i) conjunction) and no OTHER new row of this
	// batch (pairwise — the resident tree holds only stored rows). The NULL rule / empty-range exempt
	// a row, as does a partial constraint's not-TRUE predicate (§7.1); a btree exclusion probes its
	// ordered index for an equal key (§7.2). Unmetered validation, before any write.
	if len(table.Exclusions) > 0 {
		newRows := make([]storedRow, len(prepared))
		for i, pr := range prepared {
			newRows[i] = pr.row
		}
		if err := db.validateExclusions(dbScope, table, store.colTypes, newRows, nil); err != nil {
			return nil, err
		}
	}

	// FOREIGN KEY existence (constraints.md §6.4) — after all candidate rows are prepared, so the
	// check sees the statement's batch END STATE (a later row may supply an earlier row's parent
	// key; a self-reference resolves within the batch — PG's end-of-statement semantics). Unmetered
	// validation, like the PK/UNIQUE probes, and before any write (all-or-nothing). MATCH SIMPLE: a
	// row with any NULL local column is exempt; MATCH FULL exempts only an all-NULL tuple (§6.3).
	relation := table.Name
	fkTemp, _ := db.fkDomain(dbScope, table.Name)
	for fki := range table.ForeignKeys {
		fk := &table.ForeignKeys[fki]
		// The parent exists (validated at CREATE TABLE; DROP TABLE refuses to drop a referenced
		// table — §6.10), so a consistent catalog always finds it, in the FK's own domain
		// (temp-tables.md §8).
		parent, ok := db.fkSnap(fkTemp).table(fk.RefTable)
		if !ok {
			continue
		}
		// The probe matches the parent's stored key, so a collated parent key column uses the
		// PARENT's collation (§2.12).
		parentColls := db.columnCollations(parent.Columns)
		// Only a self-reference can satisfy against this statement's batch (a different parent
		// table is unchanged by this INSERT). Collect the parent keys the batch supplies.
		batch := make(map[string]struct{})
		if fk.RefTable == relation {
			for _, pr := range prepared {
				probe, ok, err := buildFkProbe(fk, parent, parentColls, pr.row, fk.RefColumns)
				if err != nil {
					return nil, err
				}
				if ok {
					batch[string(probe.bytes)] = struct{}{}
				}
			}
		}
		for _, pr := range prepared {
			probe, ok, err := buildFkProbe(fk, parent, parentColls, pr.row, fk.Columns)
			if err != nil {
				return nil, err
			}
			if !ok {
				// A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
				if fkMatchFullViolated(fk, pr.row) {
					if err := db.fkChildCheck(relation, table.Columns, fk, fkProbe{}, false, pr.row, fkTemp); err != nil {
						return nil, err
					}
				}
				continue
			}
			if _, inBatch := batch[string(probe.bytes)]; inBatch {
				continue
			}
			if err := db.fkChildCheck(relation, table.Columns, fk, probe, true, pr.row, fkTemp); err != nil {
				return nil, err
			}
		}
	}

	// Charge + enforce the ceiling BEFORE phase 2 writes anything (all-or-nothing).
	meter.Charge(costs.ValueCompress * cunits)
	if err := meter.Checkpoint(); err != nil {
		return nil, err
	}

	// The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the validated
	// rows — every check has passed, nothing is written yet, so subqueries in the list read
	// the pre-statement snapshot and a 54P01 here leaves the store untouched.
	var returned [][]Value
	if returning != nil {
		prows := make([]storedRow, len(prepared))
		for i := range prepared {
			prows[i] = prepared[i].row
		}
		var err error
		if returned, err = db.projectReturning(returning, prows, nil, params, ctes, meter); err != nil {
			return nil, err
		}
	}

	// Phase 2 — stage the validated rows, then their index entries. A synthetic
	// rowid is allocated here, in row order, so a failed validation pass burns none
	// (spec/fileformat/format.md, spec/design/grammar.md §12). Append the final storage key to
	// each phase-1 entry prefix (byte-identical to building the entry with the key directly —
	// indexes.md §3/§4). A GiST edit can exhaust the statement budget during staging.
	indexInserts := make([][]indexEntry, len(table.Indexes))
	for _, pr := range prepared {
		key := pr.key
		if key == nil {
			key = encodeInt(scalarInt64, store.AllocRowid())
		}
		for k := range table.Indexes {
			for _, p := range pr.prefixes[k] {
				ek := append(append([]byte{}, p...), key...)
				indexInserts[k] = append(indexInserts[k], indexEntry{ek, len(key)})
			}
		}
		ok, err := store.Insert(key, pr.row)
		if err != nil {
			return nil, err
		}
		if !ok {
			// A collision here can only happen under the writable-CTE read pin (writable-cte.md §7):
			// an EARLIER data-modifying sub-statement of the same WITH staged this key, which phase 1
			// (reading the pin) did not see. Matches PostgreSQL's unique violation; the whole statement
			// aborts all-or-nothing. For a single statement, phase 1 already caught every duplicate, so
			// this is never reached.
			return nil, newUniqueViolation(table.Name, pkeyName(table.Name))
		}
	}
	for k, def := range table.Indexes {
		istore := db.writeIndexStoreScoped(dbScope, table.Name, def.Name)
		if def.Kind == indexGin && len(indexInserts[k]) >= ginBatchMin {
			ok, err := ginEditEntries(istore, indexInserts[k], true, meter)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, newUniqueViolation(table.Name, def.Name)
			}
			continue
		}
		for _, ek := range indexInserts[k] {
			inserted, err := indexEntryInsert(istore, def.Kind, ek.key, ek.skeyLen, meter)
			if err != nil {
				return nil, err
			}
			if !inserted {
				// A cross-sub-statement unique-index collision under the read pin (as above).
				return nil, newUniqueViolation(table.Name, def.Name)
			}
		}
	}
	if err := db.syncPendingWrites(meter); err != nil {
		return nil, err
	}
	return returned, nil
}

// insertOne is the plain one-candidate INSERT ... VALUES specialization. It retains the general
// path's validation and write order (constraints.md §7) but needs no within-batch maps, stringified
// byte keys, prepared-row slice, or per-index write buffers.
func (db *engine) insertOne(table *catTable, store *tableStore, dbScope *string, pk []int, checks []namedCheck, viewChecks []viewCheck, defaultExprs []*rExpr, rindexes []resolvedIndex, colls []*compiledCollation, rng *stmtRng, provided []int, values []Value, returning []*rExpr, params []Value, ctes cteCtx, meter *costMeter) ([][]Value, error) {
	var err error
	env := &evalEnv{exec: db, rng: rng}

	row, err := db.buildInsertRow(table, store.colTypes, provided, values, defaultExprs, rng, meter)
	if err != nil {
		return nil, err
	}

	if len(checks) > 0 {
		if err := meter.Step(); err != nil {
			return nil, err
		}
		if err := evalChecks(checks, table.Name, row, env, meter); err != nil {
			return nil, err
		}
	}

	var key []byte
	if len(pk) > 0 {
		key, err = encodePkKey(store.colTypes, pk, colls, row)
		if err != nil {
			return nil, err
		}
		if _, exists, err := db.lkpStoreScoped(dbScope, table.Name).Get(key); err != nil {
			return nil, err
		} else if exists {
			return nil, newUniqueViolation(table.Name, pkeyName(table.Name)).
				withDetail(db.pkDetail(table.Name, table.Columns, pk, row, detailExists))
		}
	}

	for i := range rindexes {
		rindex := &rindexes[i]
		if !rindex.Unique {
			continue
		}
		prefix, ok, err := indexPrefixKey(store.colTypes, colls, rindex, row, env)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		stored, err := db.relationSnap(dbScope, table.Name).indexStore(rindex.Name).RangeEntries(uniqueProbeBound(prefix))
		if err != nil {
			return nil, err
		}
		if len(stored) > 0 {
			return nil, newUniqueViolation(table.Name, rindex.Name).
				withDetail(db.indexDetailByName(table, rindex, row, detailExists))
		}
	}

	kb := key
	var placeholder [8]byte
	if kb == nil {
		kb = placeholder[:]
	}
	cunits := int64(store.WriteCompressUnits(kb, row))

	// One group per index remains necessary because one GIN row can produce several entries. The
	// batch-only outer row dimension is gone, and these owned prefixes become final entries in place.
	indexEntries := make([][][]byte, len(rindexes))
	for i := range rindexes {
		indexEntries[i], err = indexEntryKeys(table.Columns, store.colTypes, colls, &rindexes[i], nil, row, env)
		if err != nil {
			return nil, err
		}
	}
	if err := evalViewChecks(viewChecks, row, env, meter); err != nil {
		return nil, err
	}

	// EXCLUDE before FOREIGN KEY, as the batch path (constraints.md §7).
	if err := db.validateExclusions(dbScope, table, store.colTypes, []storedRow{row}, nil); err != nil {
		return nil, err
	}

	relation := table.Name
	fkTemp, _ := db.fkDomain(dbScope, table.Name)
	for fki := range table.ForeignKeys {
		fk := &table.ForeignKeys[fki]
		parent, ok := db.fkSnap(fkTemp).table(fk.RefTable)
		if !ok {
			continue
		}
		parentColls := db.columnCollations(parent.Columns)
		var supplied fkProbe
		suppliedOK := false
		if fk.RefTable == relation {
			supplied, suppliedOK, err = buildFkProbe(fk, parent, parentColls, row, fk.RefColumns)
			if err != nil {
				return nil, err
			}
		}
		probe, probeOK, err := buildFkProbe(fk, parent, parentColls, row, fk.Columns)
		if err != nil {
			return nil, err
		}
		if !probeOK {
			// A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
			if fkMatchFullViolated(fk, row) {
				if err := db.fkChildCheck(relation, table.Columns, fk, fkProbe{}, false, row, fkTemp); err != nil {
					return nil, err
				}
			}
			continue
		}
		if suppliedOK && bytes.Equal(supplied.bytes, probe.bytes) {
			continue
		}
		if err := db.fkChildCheck(relation, table.Columns, fk, probe, true, row, fkTemp); err != nil {
			return nil, err
		}
	}

	meter.Charge(costs.RowWrite + costs.ValueCompress*cunits)
	if err := meter.Checkpoint(); err != nil {
		return nil, err
	}

	var returned [][]Value
	if returning != nil {
		returned, err = db.projectReturning(returning, []storedRow{row}, nil, params, ctes, meter)
		if err != nil {
			return nil, err
		}
	}

	if key == nil {
		key = encodeInt(scalarInt64, store.AllocRowid())
	}
	for i := range indexEntries {
		for j := range indexEntries[i] {
			indexEntries[i][j] = append(indexEntries[i][j], key...)
		}
	}
	inserted, err := store.Insert(key, row)
	if err != nil {
		return nil, err
	}
	if !inserted {
		return nil, newUniqueViolation(table.Name, pkeyName(table.Name))
	}
	for i, def := range table.Indexes {
		istore := db.writeIndexStoreScoped(dbScope, table.Name, def.Name)
		for _, entry := range indexEntries[i] {
			inserted, err := indexEntryInsert(istore, def.Kind, entry, len(key), meter)
			if err != nil {
				return nil, err
			}
			if !inserted {
				return nil, newUniqueViolation(table.Name, def.Name)
			}
		}
	}
	if err := db.syncPendingWrites(meter); err != nil {
		return nil, err
	}
	return returned, nil
}

// buildInsertRow builds + coerces one INSERT candidate row in column order (constraints.md §7 step
// 1): an omitted column takes its default — a constant, or its expression evaluated for this row
// through the shared per-statement seam/clock (constraints.md §2; evalDefault charges operator_eval
// for an expression default). NOT NULL is enforced over the COMPLETE row, so a later column's
// coercion/default error wins over an earlier NULL, and the 23502 can carry the whole failing row
// (PostgreSQL's order — error-fields.md §9.5). A column-store failure (23502/22003/22001) is stamped
// with the target relation, which is in scope here, not inside the coercion (error-fields.md §4).
// colTypes are the columns' resolved ColTypes (a scalar, or a composite resolved to its field tree),
// for composite-aware store coercion (spec/design/composite.md §4).
func (db *engine) buildInsertRow(table *catTable, colTypes []colType, provided []int, values []Value, defaultExprs []*rExpr, rng *stmtRng, meter *costMeter) (storedRow, error) {
	row := make(storedRow, len(table.Columns))
	nullCol := -1
	hasGenerated := false
	for i, col := range table.Columns {
		// A stored generated column's slot is a placeholder until the base row is built
		// (generated-columns.md §3.1); defaultExprs[i] holds its resolved expression.
		if col.Generated != nil {
			hasGenerated = true
			row[i] = NullValue()
			continue
		}
		var candidate Value
		if p := provided[i]; p >= 0 {
			candidate = values[p]
		} else {
			dv, err := db.evalDefault(col, defaultExprs[i], rng, meter)
			if err != nil {
				return nil, err
			}
			candidate = dv
		}
		if col.NotNull && candidate.kind == ValNull {
			// The domain check is part of the value's assignment, before the column's own NOT NULL
			// (domain.md §4).
			if err := db.enforceColumnDomain(&col, NullValue(), rng, meter); err != nil {
				return nil, err
			}
			if nullCol < 0 {
				nullCol = i
			}
			row[i] = NullValue()
			continue
		}
		v, err := coerceForStore(candidate, colTypes[i], columnTypmod(&col), col.NotNull, col.Name, db.meteredInputZone(meter))
		if err != nil {
			err = assignmentHint(stampTable(err, table.Name))
			if p := provided[i]; p >= 0 {
				err = atSlot(err, p)
			}
			return nil, err
		}
		if err := db.enforceColumnDomain(&col, v, rng, meter); err != nil {
			return nil, err
		}
		row[i] = v
	}
	if hasGenerated {
		var err error
		if nullCol, err = db.computeGenerated(table.Columns, colTypes, defaultExprs, row, rng, meter, table.Name, nullCol); err != nil {
			return nil, err
		}
	}
	if nullCol >= 0 {
		return nil, db.notNullRowViolation(table.Name, table.Columns[nullCol].Name, row)
	}
	return row, nil
}

// fkChildCheck settles one child row's foreign-key check (constraints.md §6.4) once the caller has
// handled this statement's own batch: probe is the row's parent probe, or probeOK is false when
// MATCH FULL rejects a partly-NULL tuple (§6.3). Inside a data-modifying WITH the check is queued
// for the end of the whole statement instead, so a parent a LATER sub-statement writes satisfies
// it (writable-cte.md §7).
func (db *engine) fkChildCheck(relation string, columns []catColumn, fk *foreignKey, probe fkProbe, probeOK bool, row storedRow, temp bool) error {
	if db.session.fkStatementDefer {
		db.session.fkDeferredChecks = append(db.session.fkDeferredChecks, fkDeferredCheck{
			child: true, relation: relation, columns: columns, fk: *fk, probe: probe,
			probeOK: probeOK, row: row, temp: temp,
		})
		return nil
	}
	return db.fkChildVerdict(relation, columns, fk, probe, probeOK, row, temp)
}

// fkChildVerdict is the immediate child-side verdict behind fkChildCheck.
func (db *engine) fkChildVerdict(relation string, columns []catColumn, fk *foreignKey, probe fkProbe, probeOK bool, row storedRow, temp bool) error {
	if !probeOK {
		return newFKViolationMatchFull(relation, fk.Name)
	}
	hit, err := db.fkProbeHits(probe, fk.RefTable, temp)
	if err != nil {
		return err
	}
	if !hit {
		return newFKViolationInsert(relation, fk.Name).
			withDetail(db.fkChildDetail(relation, columns, fk, row))
	}
	return nil
}

// exclusionCheck is one EXCLUDE constraint resolved for a statement (spec/design/gist.md §7): the
// constraint and its backing index resolved — the partial predicate (§7.1) and, for USING btree
// (§7.2), the ordered key the equality probe builds.
type exclusionCheck struct {
	exc    exclusionConstraint
	rindex resolvedIndex
	// table and ncols are the constrained table's name and column count; recheck[i] is element i's
	// host operator (builtin-registration.md §7 step 7d) resolved over (its column, the synthetic
	// column ncols), nil for a built-in element.
	table   string
	ncols   int
	recheck []*rExpr
}

// newExclusionCheck resolves one exclusion constraint for a statement over its resolved backing
// index (gist.md §7). A host operator element resolves its operator over (type, type) from the
// current registry (a missing one is resolution's 42883) and verifies its function against the
// backing index's recorded dependency (XX002 when its component or version changed: the
// constraint refuses writes until REINDEX re-records it; builtin-registration.md §7 step 7d).
func (db *engine) newExclusionCheck(table *catTable, exc exclusionConstraint, def *indexDef, rindex resolvedIndex) (*exclusionCheck, error) {
	chk := &exclusionCheck{exc: exc, rindex: rindex, table: table.Name, ncols: len(table.Columns)}
	for i, el := range exc.Elements {
		if el.Op != exclHost {
			continue
		}
		r, err := db.exclusionRecheck(table, def, exc.Name, el)
		if err != nil {
			return nil, err
		}
		if chk.recheck == nil {
			chk.recheck = make([]*rExpr, len(exc.Elements))
		}
		chk.recheck[i] = r
	}
	return chk, nil
}

// exclusionRecheck resolves an exclHost element's operator as `col SYMBOL col` against the table,
// then points its right operand at the synthetic column ncols, so one evaluation compares two
// rows' values.
func (db *engine) exclusionRecheck(table *catTable, def *indexDef, name string, el exclusionElement) (*rExpr, error) {
	col := quoteIdentifier(table.Columns[el.Column].Name)
	ast, err := parseExpression(col + " " + el.Symbol + " " + col)
	if err != nil {
		return nil, err
	}
	s := indexScope(db, table)
	if err := s.bindStored(def.HostDeps); err != nil {
		return nil, err
	}
	node, _, err := resolve(s, ast, nil, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil {
		return nil, err
	}
	var right **rExpr
	switch {
	case node.kind == reHostFunc && len(node.sargs) == 2:
		hf := node.hostEntry(db.hostRegistry())
		if !hostDepMatches(hf, def.HostDeps) {
			return nil, newError(CollationVersionMismatch, "exclusion constraint "+name+" depends on host function "+
				hostCallText(node, hf)+" whose registered component/version no longer matches the file; "+
				"the constraint refuses writes until its index is rebuilt")
		}
		right = &node.sargs[1]
	case node.kind == reCompare:
		right = &node.rhs
	}
	if right == nil || *right == nil || (*right).kind != reColumn {
		return nil, newError(DataCorrupted, "exclusion constraint "+name+" has an operator that does not resolve over its column")
	}
	moved := **right
	moved.index = len(table.Columns)
	*right = &moved
	return node, nil
}

// exclusionHostHolds evaluates element i's host operator between two non-NULL values: true only
// when it yields TRUE.
func (db *engine) exclusionHostHolds(chk *exclusionCheck, i int, a, b Value) (bool, error) {
	row := make(storedRow, chk.ncols+1)
	row[chk.exc.Elements[i].Column] = a
	row[chk.ncols] = b
	env := db.indexMaintEnv()
	return chk.recheck[i].evalFilter(row, env, env.exec.session.scratchMeter())
}

// exclusionRowConflicts reports whether a candidate stored row the GiST probe found conflicts with
// the probing row on every host element, the recheck a host opclass's lossy Consistent needs (the
// built-in elements' leaf match is exact).
func (db *engine) exclusionRowConflicts(chk *exclusionCheck, other, row storedRow) (bool, error) {
	for i, r := range chk.recheck {
		if r == nil {
			continue
		}
		ci := chk.exc.Elements[i].Column
		a, err := residentValue(other[ci])
		if err != nil {
			return false, err
		}
		b, err := residentValue(row[ci])
		if err != nil {
			return false, err
		}
		if a.kind == ValNull || b.kind == ValNull {
			return false, nil
		}
		ok, err := db.exclusionHostHolds(chk, i, a, b)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// exclusionKey is a participating row's exclusion probe key (gist.md §7): the backing ordered
// index's slot prefix for a btree exclusion (§7.2 — two rows conflict iff the prefixes are equal),
// or the GiST conjunction query.
type exclusionKey struct {
	btree  bool
	prefix []byte
	query  []gistQuery
	strats []gistStrategy
	// row is the probing row, for a host operator's recheck.
	row storedRow
}

// exclusionKeysConflict reports whether two participating rows conflict under one exclusion
// constraint, given their probe keys (gist.md §7): equal prefixes for a btree exclusion, the full
// (expr_i op_i) conjunction for a GiST one.
func (db *engine) exclusionKeysConflict(columns []catColumn, chk *exclusionCheck, ka exclusionKey, a storedRow, kb exclusionKey, b storedRow) (bool, error) {
	if ka.btree && kb.btree {
		return bytes.Equal(ka.prefix, kb.prefix), nil
	}
	return db.exclusionPairConflicts(columns, chk, a, b)
}

// exclusionChecks resolves a table's EXCLUDE constraints for one statement (spec/design/gist.md
// §7): each constraint with its backing index resolved — the partial predicate (§7.1) and, for a
// btree exclusion (§7.2), the ordered key. A backing index whose stored predicate did not parse is
// XX003 (unparsable-definitions.md §3.4): such a constraint cannot be enforced.
func (db *engine) exclusionChecks(table *catTable) ([]exclusionCheck, error) {
	out := make([]exclusionCheck, 0, len(table.Exclusions))
	for _, exc := range table.Exclusions {
		pos := -1
		for i := range table.Indexes {
			if table.Indexes[i].Name == exc.Index {
				pos = i
				break
			}
		}
		if pos < 0 {
			return nil, newError(DataCorrupted, "an exclusion constraint has its backing index")
		}
		rindex, err := db.resolveIndex(table, table.Indexes[pos])
		if err != nil {
			return nil, err
		}
		chk, err := db.newExclusionCheck(table, exc, &table.Indexes[pos], rindex)
		if err != nil {
			return nil, err
		}
		out = append(out, *chk)
	}
	return out, nil
}

// exclusionParticipates reports whether row participates in an exclusion constraint at all:
// always, unless the constraint is partial and its predicate is not TRUE for the row (gist.md §7.1
// — PostgreSQL's partial exclusion; the predicate eval is unmetered, like a partial index's).
func (db *engine) exclusionParticipates(chk *exclusionCheck, row storedRow) (bool, error) {
	return indexRowQualifies(&chk.rindex, row, db.indexMaintEnv())
}

// exclusionKeyFor is a row's exclusion probe key (gist.md §7), or ok=false when the row can never
// conflict: its predicate is not TRUE (§7.1), an excluded column is NULL (the NULL rule), or a &&
// column holds the empty range. A btree exclusion's key (§7.2) is the backing ordered index's slot
// prefix — two participating rows conflict iff their prefixes are equal, exactly UNIQUE's rule —
// and a GiST exclusion's the conjunction query.
func (db *engine) exclusionKeyFor(chk *exclusionCheck, columns []catColumn, colTypes []colType, colls []*compiledCollation, row storedRow) (exclusionKey, bool, error) {
	if chk.rindex.Kind == indexBtree {
		// indexPrefix applies the predicate and the NULL rule.
		prefix, ok, err := db.indexPrefix(colTypes, colls, &chk.rindex, row)
		if err != nil || !ok {
			return exclusionKey{}, false, err
		}
		return exclusionKey{btree: true, prefix: prefix}, true, nil
	}
	if ok, err := db.exclusionParticipates(chk, row); err != nil || !ok {
		return exclusionKey{}, false, err
	}
	q, strats, ok, err := exclusionProbeQuery(columns, chk.exc, row)
	if err != nil || !ok {
		return exclusionKey{}, false, err
	}
	return exclusionKey{query: q, strats: strats, row: row}, true, nil
}

// exclusionStoredConflict returns the stored row a participating new row conflicts with under one
// exclusion constraint (gist.md §7), skipping the rows this statement rewrites (rewritten storage
// keys — an UPDATE's vacated old rows; nil for INSERT). The conflicting stored row is the one with
// the least storage key (a deterministic Detail — error-fields.md §9.2). The backing index holds
// only participating rows (a partial index), so every hit participates.
func (db *engine) exclusionStoredConflict(dbScope *string, table string, chk *exclusionCheck, key exclusionKey, rewritten map[string]struct{}) (storedRow, bool, error) {
	hit, found, err := db.exclusionConflictKey(dbScope, chk, key, rewritten)
	if err != nil || !found {
		return nil, false, err
	}
	// A matched entry always names a stored row; one that does not is a corrupt index.
	other, exists, err := db.lkpStoreScoped(dbScope, table).Get(hit)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, newError(DataCorrupted, "an exclusion index entry references a stored row")
	}
	return other, true, nil
}

// exclusionConflictKey is the least storage key of a stored row outside rewritten that a
// participating row with probe key key conflicts with under one exclusion constraint (gist.md §7),
// found through the backing index as the write path probes it. The integrity check passes the row's
// own storage key as rewritten (spec/design/integrity-check.md §3.4).
func (db *engine) exclusionConflictKey(dbScope *string, chk *exclusionCheck, key exclusionKey, rewritten map[string]struct{}) ([]byte, bool, error) {
	snap := db.relationSnap(dbScope, chk.table)
	if key.btree {
		// Entries sharing the prefix sit adjacent in storage-key order (indexes.md §8).
		entries, err := snap.indexStore(chk.rindex.Name).RangeEntries(uniqueProbeBound(key.prefix))
		if err != nil {
			return nil, false, err
		}
		for _, e := range entries {
			suffix := e.Key[len(key.prefix):]
			if _, own := rewritten[string(suffix)]; own {
				continue
			}
			return suffix, true, nil
		}
		return nil, false, nil
	}
	if tree := snap.gistTreeFor(chk.rindex.Name); tree != nil {
		hits, _, _, err := tree.search(key.query, key.strats, nil)
		if err != nil {
			return nil, false, err
		}
		if chk.recheck == nil {
			hit, found := leastKey(hits, rewritten)
			return hit, found, nil
		}
		// A host operator's Consistent may admit too much: the least candidate that the operator
		// confirms is the conflict (builtin-registration.md §7 step 7d).
		slices.SortFunc(hits, bytes.Compare)
		store := db.lkpStoreScoped(dbScope, chk.table)
		for _, hit := range hits {
			if _, own := rewritten[string(hit)]; own {
				continue
			}
			other, exists, err := store.Get(hit)
			if err != nil {
				return nil, false, err
			}
			if !exists {
				return nil, false, newError(DataCorrupted, "an exclusion index entry references a stored row")
			}
			ok, err := db.exclusionRowConflicts(chk, other, key.row)
			if err != nil {
				return nil, false, err
			}
			if ok {
				return hit, true, nil
			}
		}
	}
	return nil, false, nil
}

// exclusionConflictsPlanned reports whether a proposed ON CONFLICT DO NOTHING row conflicts under
// one exclusion constraint with a stored row or with an insert this statement already planned
// (planned) — the row-at-a-time visibility upsert.md §3 reproduces (gist.md §7).
func (db *engine) exclusionConflictsPlanned(dbScope *string, table string, chk *exclusionCheck, columns []catColumn, colTypes []colType, colls []*compiledCollation, row storedRow, planned []storedRow) (bool, error) {
	key, ok, err := db.exclusionKeyFor(chk, columns, colTypes, colls, row)
	if err != nil || !ok {
		return false, err
	}
	if _, hit, err := db.exclusionStoredConflict(dbScope, table, chk, key, nil); err != nil || hit {
		return hit, err
	}
	for _, p := range planned {
		pk, ok, err := db.exclusionKeyFor(chk, columns, colTypes, colls, p)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		conflict, err := db.exclusionKeysConflict(columns, chk, key, row, pk, p)
		if err != nil || conflict {
			return conflict, err
		}
	}
	return false, nil
}

// validateExclusions validates the participating rows of one statement against a table's exclusion
// constraints (gist.md §7), in constraint (name) order: each must conflict with no stored row
// outside rewritten and with no earlier row of rows (pairwise — the backing index holds only stored
// rows). The first conflict traps 23P01 with PostgreSQL's "conflicts with existing key" Detail.
// Unmetered validation, before any write. colTypes is the store's cached per-column types.
func (db *engine) validateExclusions(dbScope *string, table *catTable, colTypes []colType, rows []storedRow, rewritten map[string]struct{}) error {
	if len(table.Exclusions) == 0 || len(rows) == 0 {
		return nil
	}
	checks, err := db.exclusionChecks(table)
	if err != nil {
		return err
	}
	tcols := table.Columns
	colls := db.columnCollations(tcols)
	for ci := range checks {
		chk := &checks[ci]
		keys := make([]exclusionKey, len(rows))
		has := make([]bool, len(rows))
		for i, row := range rows {
			k, ok, err := db.exclusionKeyFor(chk, tcols, colTypes, colls, row)
			if err != nil {
				return err
			}
			keys[i], has[i] = k, ok
		}
		for i, row := range rows {
			if !has[i] {
				continue
			}
			other, conflict, err := db.exclusionStoredConflict(dbScope, table.Name, chk, keys[i], rewritten)
			if err != nil {
				return err
			}
			if conflict {
				return newExclusionViolation(table.Name, chk.exc.Name).
					withDetail(db.exclusionDetail(table.Name, tcols, chk.exc, row, other, true))
			}
		}
		for i := range rows {
			if !has[i] {
				continue
			}
			for j := 0; j < i; j++ {
				if !has[j] {
					continue
				}
				conflict, err := db.exclusionKeysConflict(tcols, chk, keys[i], rows[i], keys[j], rows[j])
				if err != nil {
					return err
				}
				if conflict {
					return newExclusionViolation(table.Name, chk.exc.Name).
						withDetail(db.exclusionDetail(table.Name, tcols, chk.exc, rows[i], rows[j], true))
				}
			}
		}
	}
	return nil
}

// foldConflictPlan folds globally-uncorrelated subqueries in a DO UPDATE's SET/WHERE once (their
// cost is added a single time — cost.md §3), exactly as UPDATE folds its assignment/filter.
func (db *engine) foldConflictPlan(plan *conflictPlan, bound []Value, accrued *int64) error {
	if plan == nil || !plan.doUpdate {
		return nil
	}
	for _, q := range plan.visibility {
		if err := db.foldUncorrelatedInRExpr(q.expr, bound, cteCtx{}, accrued); err != nil {
			return err
		}
	}
	for i := range plan.assignments {
		if err := db.foldUncorrelatedInRExpr(plan.assignments[i].source, bound, cteCtx{}, accrued); err != nil {
			return err
		}
	}
	if plan.filter != nil {
		if err := db.foldUncorrelatedInRExpr(plan.filter, bound, cteCtx{}, accrued); err != nil {
			return err
		}
	}
	return nil
}

// runInsertRows dispatches the validated candidate rows to the plain or the ON CONFLICT insert
// path, shared by both INSERT sources. Returns (rows affected, RETURNING rows): a plain insert
// affects every candidate row; an ON CONFLICT may insert, update, or skip (spec/design/upsert.md §3).
func (db *engine) runInsertRows(table *catTable, store *tableStore, dbScope *string, pk []int, checks []namedCheck, viewChecks []viewCheck, defaultExprs []*rExpr, rng *stmtRng, provided []int, rows [][]Value, conflict *conflictPlan, returning []*rExpr, params []Value, ctes cteCtx, meter *costMeter) (int64, [][]Value, error) {
	if conflict != nil {
		// ON CONFLICT is reached only for a reserved scope (an attachment target is 0A000 in
		// executeInsert). Keep dbScope so generated parent-side FK actions retain main versus temp.
		return db.insertRowsOnConflict(table, store, dbScope, pk, checks, viewChecks, defaultExprs, rng, provided, rows, conflict, returning, params, ctes, meter)
	}
	rindexes, err := db.resolveTableIndexes(table)
	if err != nil {
		return 0, nil, err
	}
	returned, err := db.insertRows(table, store, dbScope, pk, checks, viewChecks, defaultExprs, rindexes,
		db.columnCollations(table.Columns), rng, provided, rows, returning, params, ctes, meter)
	if err != nil {
		return 0, nil, err
	}
	return int64(len(rows)), returned, nil
}

// insertRowsOnConflict runs phase 1 + phase 2 of an INSERT ... ON CONFLICT (spec/design/upsert.md
// §3), the UPSERT analogue of insertRows. Phase 1 walks the candidate rows in source order,
// classifying each as a planned INSERT, a planned UPDATE of an existing row, or a SKIP; the planned
// inserts + updates are then validated against the statement END STATE (PK / unique / CHECK / FK)
// before phase 2 writes anything (all-or-nothing). returning projects the AFFECTED rows (inserts
// with an all-NULL old side, updates with their pre-update existing row). viewChecks are the
// check-option checks of an INSERT through a view (views.md §15.6/§15.7), evaluated on each row
// inserted or updated, as phase 1 decides it.
func (db *engine) insertRowsOnConflict(table *catTable, store *tableStore, dbScope *string, pk []int, checks []namedCheck, viewChecks []viewCheck, defaultExprs []*rExpr, rng *stmtRng, provided []int, rows [][]Value, plan *conflictPlan, returning []*rExpr, params []Value, ctes cteCtx, meter *costMeter) (int64, [][]Value, error) {
	n := len(table.Columns)
	relation := table.Name
	// Per-column frozen collations for the collated text key form (§2.12), resolved before any
	// mutation; nil everywhere for a C-only / non-text table (the fast path).
	colls := db.columnCollations(table.Columns)
	// Resolve the indexes once (column ordinals + resolved expression keys — indexes.md §4),
	// parallel to table.Indexes; every uniqueness probe / entry build below evaluates any
	// expression key through it (unmetered, via db.indexPrefix / db.indexEntries).
	rindexes, err := db.resolveTableIndexes(table)
	if err != nil {
		return 0, nil, err
	}
	// The unique-index positions in table.Indexes (for the no-target skip test + end-state pass).
	var uniqIdx []int
	for i, def := range table.Indexes {
		if def.Unique {
			uniqIdx = append(uniqIdx, i)
		}
	}

	// The exclusion constraints (gist.md §7), parallel to table.Exclusions — the no-target DO
	// NOTHING arbiter skips on any of them, an ON CONSTRAINT exclusion arbiter on its own
	// (upsert.md §2).
	excChecks, err := db.exclusionChecks(table)
	if err != nil {
		return 0, nil, err
	}

	// A planned update: the existing row's old storage key, its new one (they differ when the DO
	// UPDATE assigned a primary-key column — a re-key, upsert.md §5), and its new and old values.
	type pendingUpdate struct {
		key    []byte
		newKey []byte
		newRow storedRow
		oldRow storedRow
	}
	var inserts []storedRow
	var updates []pendingUpdate
	// The overlay (upsert.md §3): per arbiter, the arbiter keys of rows this statement inserted or
	// updated (an update's NEW key — the §4 second-affect rule), and the storage keys of the
	// committed rows it updated (their committed arbiter entry no longer describes them).
	affectedArb := make([]map[string]struct{}, len(plan.arbiters))
	for a := range affectedArb {
		affectedArb[a] = make(map[string]struct{})
	}
	affectedStored := make(map[string]struct{})
	pkAssigned := false
	if plan.doUpdate {
		for _, m := range pk {
			if plan.written(m) {
				pkAssigned = true
			}
		}
	}
	// For the no-target DO NOTHING path: the planned inserts' keys/prefixes, so an in-batch
	// duplicate is skipped (the arbiter path uses the overlay instead).
	insPk := make(map[string]struct{})
	insPrefixes := make([]map[string]struct{}, len(uniqIdx))
	for i := range insPrefixes {
		insPrefixes[i] = make(map[string]struct{})
	}
	// The check option of an INSERT through a view (views.md §15.7): each row phase 1 decides to
	// insert, and each updated row, right after its CHECK constraints and the conflict decision. A
	// row DO NOTHING skips, or that a DO UPDATE WHERE leaves alone, is not checked. (A view's WHERE
	// reads no parameter or statement CTE, as in insertRows.)
	viewCheck := func(row storedRow) error {
		return evalViewChecks(viewChecks, row, &evalEnv{exec: db, rng: rng}, meter)
	}

	for r, values := range rows {
		// Build + coerce the candidate row, then CHECK — the INSERT per-row order (NOT NULL
		// before CHECK before conflict; constraints.md §4.4).
		row, err := db.buildInsertRow(table, store.colTypes, provided, values, defaultExprs, rng, meter)
		if err != nil {
			return 0, nil, atRow(err, r)
		}
		if len(checks) > 0 {
			if err := meter.Step(); err != nil {
				return 0, nil, err
			}
			env := &evalEnv{exec: db, rng: rng}
			if err := evalChecks(checks, relation, row, env, meter); err != nil {
				return 0, nil, err
			}
		}

		if len(plan.arbiters) == 0 {
			// No-target DO NOTHING: skip on ANY uniqueness conflict (committed OR an earlier
			// planned insert); else insert (upsert.md §2/§3).
			var pkk []byte
			if len(pk) > 0 {
				k, err := encodePkKey(store.colTypes, pk, colls, row)
				if err != nil {
					return 0, nil, err
				}
				pkk = k
			}
			committed, err := db.rowConflictsCommitted(dbScope, store, table, pk, colls, rindexes, row)
			if err != nil {
				return 0, nil, err
			}
			inBatch := false
			if pkk != nil {
				if _, dup := insPk[string(pkk)]; dup {
					inBatch = true
				}
			}
			if !inBatch {
				for u, ix := range uniqIdx {
					prefix, ok, err := db.indexPrefix(store.colTypes, colls, &rindexes[ix], row)
					if err != nil {
						return 0, nil, err
					}
					if ok {
						if _, dup := insPrefixes[u][string(prefix)]; dup {
							inBatch = true
							break
						}
					}
				}
			}
			if committed || inBatch {
				continue // skip
			}
			// An exclusion conflict is a conflict too (PostgreSQL arbitrates every exclusion
			// constraint for a no-target DO NOTHING).
			excluded := false
			for ci := range excChecks {
				hit, err := db.exclusionConflictsPlanned(dbScope, table.Name, &excChecks[ci], table.Columns, store.colTypes, colls, row, inserts)
				if err != nil {
					return 0, nil, err
				}
				if hit {
					excluded = true
					break
				}
			}
			if excluded {
				continue // skip
			}
			if pkk != nil {
				insPk[string(pkk)] = struct{}{}
			}
			for u, ix := range uniqIdx {
				prefix, ok, err := db.indexPrefix(store.colTypes, colls, &rindexes[ix], row)
				if err != nil {
					return 0, nil, err
				}
				if ok {
					insPrefixes[u][string(prefix)] = struct{}{}
				}
			}
			if err := viewCheck(row); err != nil {
				return 0, nil, err
			}
			inserts = append(inserts, row)
			continue
		}

		// An ON CONSTRAINT exclusion arbiter (DO NOTHING only — resolveOnConflict rejects DO UPDATE
		// with 42809): skip a row this constraint excludes against a stored row or an earlier planned
		// insert; any other conflict is caught by the end-state validation.
		if len(plan.arbiters) == 1 && plan.arbiters[0].isExclusion {
			hit, err := db.exclusionConflictsPlanned(dbScope, table.Name, &excChecks[plan.arbiters[0].exclusionPos], table.Columns, store.colTypes, colls, row, inserts)
			if err != nil {
				return 0, nil, err
			}
			if hit {
				continue // skip
			}
			if err := viewCheck(row); err != nil {
				return 0, nil, err
			}
			inserts = append(inserts, row)
			continue
		}

		// Arbiters present (DO UPDATE always; DO NOTHING with a target). §3 step 1: the row's key on
		// each arbiter (none when NULL-bearing, or outside a partial arbiter's predicate — it never
		// conflicts there).
		keys := make([][]byte, len(plan.arbiters))
		hasKey := make([]bool, len(plan.arbiters))
		for a := range plan.arbiters {
			ak, ok, err := db.arbiterProbeKey(&plan.arbiters[a], store.colTypes, pk, colls, rindexes, row)
			if err != nil {
				return 0, nil, err
			}
			keys[a], hasKey[a] = ak, ok
		}
		// §3 steps 2–3, arbiter by arbiter in order: the first arbiter on which the row meets an
		// UNAFFECTED committed row decides a conflict with it; the first on which it meets a row this
		// statement already inserted or updated decides a second affect (§4). A committed row this
		// statement already updated is found, if at all, by its new key.
		var existKey []byte
		var existRow storedRow
		found := false
		secondAffect := false
		for a := range plan.arbiters {
			if !hasKey[a] {
				continue
			}
			ak := keys[a]
			ek, er, hit, err := db.arbiterExisting(dbScope, &plan.arbiters[a], store, table, ak)
			if err != nil {
				return 0, nil, err
			}
			if hit {
				if _, done := affectedStored[string(ek)]; !done {
					existKey, existRow, found = ek, er, true
					break
				}
			}
			if _, dup := affectedArb[a][string(ak)]; dup {
				secondAffect = true
				break
			}
		}
		if !found {
			if secondAffect {
				if plan.doUpdate {
					return 0, nil, newError(CardinalityViolation,
						"ON CONFLICT DO UPDATE command cannot affect row a second time")
				}
				continue // DO NOTHING → skip
			}
			// No conflict on any arbiter → insert (a non-arbiter conflict is caught by the
			// end-state validation below).
			for a, k := range keys {
				if hasKey[a] {
					affectedArb[a][string(k)] = struct{}{}
				}
			}
			if err := viewCheck(row); err != nil {
				return 0, nil, err
			}
			inserts = append(inserts, row)
			continue
		}
		if !plan.doUpdate {
			continue // DO NOTHING → skip
		}
		// DO UPDATE: the combined eval row [existing | proposed] the §5 scope resolves against.
		combined := make(storedRow, 0, 2*n)
		combined = append(combined, existRow...)
		combined = append(combined, row...)
		// Through a view, the existing row must be visible through every view in the chain before
		// anything else of the DO UPDATE runs (views.md §15.7, 55000). A view's WHERE reads no
		// parameter.
		if err := evalConflictVisibility(plan.visibility, existRow, &evalEnv{exec: db, rng: rng}, meter); err != nil {
			return 0, nil, err
		}
		env := &evalEnv{exec: db, params: params, rng: rng}
		// An optional WHERE that is not TRUE skips the update (existing row unchanged, not
		// returned, and still unaffected — a later proposal may conflict with it again).
		if plan.filter != nil {
			v, err := plan.filter.evalFilter(combined, env, meter)
			if err != nil {
				return 0, nil, err
			}
			if !v {
				continue
			}
		}
		newRow := make(storedRow, n)
		copy(newRow, existRow)
		nullCol := -1
		for _, ap := range plan.assignments {
			raw, err := ap.source.eval(combined, env, meter)
			if err != nil {
				return 0, nil, err
			}
			// NOT NULL over the complete new row (error-fields.md §9.5).
			if ap.notNull && raw.kind == ValNull {
				if err := db.applyAssignDomain(ap, NullValue(), env.rng, meter); err != nil {
					return 0, nil, err
				}
				if nullCol < 0 {
					nullCol = ap.idx
				}
				newRow[ap.idx] = NullValue()
				continue
			}
			checked, err := ap.check(raw, db.meteredInputZone(meter))
			if err != nil {
				return 0, nil, stampTable(err, relation)
			}
			if err := db.applyAssignDomain(ap, checked, env.rng, meter); err != nil {
				return 0, nil, err
			}
			newRow[ap.idx] = checked
		}
		// Recompute generated columns reading a SET target, before NOT NULL
		// (generated-columns.md §3.2).
		if plan.generated != nil {
			var err error
			if nullCol, err = db.computeGenerated(table.Columns, store.colTypes, plan.generated, newRow, rng, meter, relation, nullCol); err != nil {
				return 0, nil, err
			}
		}
		if nullCol >= 0 {
			return 0, nil, db.notNullRowViolation(relation, table.Columns[nullCol].Name, newRow)
		}
		if len(checks) > 0 {
			cenv := &evalEnv{exec: db, rng: rng}
			if err := evalChecks(checks, relation, newRow, cenv, meter); err != nil {
				return 0, nil, err
			}
		}
		if err := viewCheck(newRow); err != nil {
			return 0, nil, err
		}
		// Assigning a key member re-keys the row (upsert.md §5).
		// A key member is resolved, as an UPDATE's is.
		for _, m := range pk {
			if newRow[m].kind == valUnfetched {
				if newRow[m], err = store.resolveValue(m, newRow[m].unfetched()); err != nil {
					return 0, nil, err
				}
			}
		}
		newKey := existKey
		if pkAssigned {
			if newKey, err = encodePkKey(store.colTypes, pk, colls, newRow); err != nil {
				return 0, nil, err
			}
		}
		// An unwritten large value carried from the existing row stays deferred where the new row's
		// plan stores it in its stored form, as an UPDATE's does (large-values.md §15.2).
		if newRow, err = store.settleCarried(newKey, newRow); err != nil {
			return 0, nil, err
		}
		for a := range plan.arbiters {
			nak, ok, err := db.arbiterProbeKey(&plan.arbiters[a], store.colTypes, pk, colls, rindexes, newRow)
			if err != nil {
				return 0, nil, err
			}
			if ok {
				affectedArb[a][string(nak)] = struct{}{}
			}
		}
		affectedStored[string(existKey)] = struct{}{}
		updates = append(updates, pendingUpdate{key: existKey, newKey: newKey, newRow: newRow, oldRow: existRow})
	}

	// End-state validation (upsert.md §3), before any write. PRIMARY KEY: each insert's key — and,
	// once an update re-keys its row, each updated row's new key — must be distinct from the others
	// and free in the committed store, where an updated row's old key counts as vacated. A collision
	// is 23505 on <table>_pkey (inserts checked first, then updates, each in phase-1 order). Without
	// a re-key an update keeps its key, so only the inserts are probed.
	rekeyed := false
	for _, u := range updates {
		if !bytes.Equal(u.key, u.newKey) {
			rekeyed = true
			break
		}
	}
	if len(pk) > 0 && (len(inserts) > 0 || rekeyed) {
		rewritten := make(map[string]struct{})
		if rekeyed {
			for _, u := range updates {
				rewritten[string(u.key)] = struct{}{}
			}
		}
		type keyedRow struct {
			key []byte
			row storedRow
		}
		keyed := make([]keyedRow, 0, len(inserts)+len(updates))
		for _, row := range inserts {
			k, err := encodePkKey(store.colTypes, pk, colls, row)
			if err != nil {
				return 0, nil, err
			}
			keyed = append(keyed, keyedRow{k, row})
		}
		if rekeyed {
			for _, u := range updates {
				keyed = append(keyed, keyedRow{u.newKey, u.newRow})
			}
		}
		seen := make(map[string]struct{}, len(keyed))
		for _, kr := range keyed {
			if _, exists, err := store.Get(kr.key); err != nil {
				return 0, nil, err
			} else if _, vacated := rewritten[string(kr.key)]; exists && !vacated {
				return 0, nil, newUniqueViolation(relation, pkeyName(relation)).
					withDetail(db.pkDetail(relation, table.Columns, pk, kr.row, detailExists))
			}
			if _, dup := seen[string(kr.key)]; dup {
				return 0, nil, newUniqueViolation(relation, pkeyName(relation)).
					withDetail(db.pkDetail(relation, table.Columns, pk, kr.row, detailExists))
			}
			seen[string(kr.key)] = struct{}{}
		}
	}

	// UNIQUE indexes: validate the END STATE over the updated NEW rows + the inserted rows
	// (indexes.md §8 — the same end-state model as UPDATE).
	if len(uniqIdx) > 0 && (len(inserts) > 0 || len(updates) > 0) {
		rewritten := make(map[string]struct{}, len(updates))
		for _, u := range updates {
			rewritten[string(u.key)] = struct{}{}
		}
		newRows := make([]storedRow, 0, len(updates)+len(inserts))
		for _, u := range updates {
			newRows = append(newRows, u.newRow)
		}
		newRows = append(newRows, inserts...)
		for _, ix := range uniqIdx {
			def := table.Indexes[ix]
			rindex := &rindexes[ix]
			istore := db.relationSnap(dbScope, table.Name).indexStore(def.Name)
			batch := make(map[string]struct{})
			for _, newRow := range newRows {
				prefix, ok, err := db.indexPrefix(store.colTypes, colls, rindex, newRow)
				if err != nil {
					return 0, nil, err
				}
				if !ok {
					continue
				}
				conflict := false
				if _, dup := batch[string(prefix)]; dup {
					conflict = true
				} else {
					entries, err := istore.RangeEntries(uniqueProbeBound(prefix))
					if err != nil {
						return 0, nil, err
					}
					for _, e := range entries {
						if _, own := rewritten[string(e.Key[len(prefix):])]; !own {
							conflict = true
							break
						}
					}
				}
				if conflict {
					return 0, nil, newUniqueViolation(table.Name, def.Name).
						withDetail(db.indexDetail(table.Name, table.Columns, &def, rindex, newRow, detailExists))
				}
				batch[string(prefix)] = struct{}{}
			}
		}
	}

	// EXCLUDE (gist.md §7) over the END STATE, before FOREIGN KEY as INSERT and UPDATE: each inserted row and each
	// updated NEW row must conflict with no stored row the statement keeps (an updated row's old
	// version is vacated) and with no other new row. A conflict a DO NOTHING arbiter covers was
	// skipped in phase 1, so what remains is a non-arbiter conflict — 23P01.
	{
		rewritten := make(map[string]struct{}, len(updates))
		excRows := make([]storedRow, 0, len(updates)+len(inserts))
		for _, u := range updates {
			rewritten[string(u.key)] = struct{}{}
			excRows = append(excRows, u.newRow)
		}
		excRows = append(excRows, inserts...)
		if err := db.validateExclusions(dbScope, table, store.colTypes, excRows, rewritten); err != nil {
			return 0, nil, err
		}
	}

	// FOREIGN KEY child-side (constraints.md §6.4): each inserted row, and each updated row that
	// assigned an FK local column, must reference an existing parent key — the committed parent
	// state plus (for a self-reference) the statement's end state.
	assigned := make(map[int]struct{})
	if plan.doUpdate {
		for _, ap := range plan.assignments {
			assigned[ap.idx] = struct{}{}
		}
		for i, g := range plan.generated {
			if g != nil {
				assigned[i] = struct{}{}
			}
		}
	}
	fkTemp, _ := db.fkDomain(dbScope, table.Name)
	for fki := range table.ForeignKeys {
		fk := &table.ForeignKeys[fki]
		parent, ok := db.fkSnap(fkTemp).table(fk.RefTable)
		if !ok {
			continue
		}
		// The probe matches the parent's stored key, so a collated parent key column uses the
		// PARENT's collation (§2.12).
		parentColls := db.columnCollations(parent.Columns)
		checkUpdates := false
		for _, c := range fk.Columns {
			if _, ok := assigned[c]; ok {
				checkUpdates = true
				break
			}
		}
		// End-state referenced keys this statement supplies, for a self-reference.
		batch := make(map[string]struct{})
		if fk.RefTable == relation {
			for _, row := range inserts {
				probe, ok, err := buildFkProbe(fk, parent, parentColls, row, fk.RefColumns)
				if err != nil {
					return 0, nil, err
				}
				if ok {
					batch[string(probe.bytes)] = struct{}{}
				}
			}
			for _, u := range updates {
				probe, ok, err := buildFkProbe(fk, parent, parentColls, u.newRow, fk.RefColumns)
				if err != nil {
					return 0, nil, err
				}
				if ok {
					batch[string(probe.bytes)] = struct{}{}
				}
			}
		}
		toCheck := make([]storedRow, 0, len(inserts)+len(updates))
		toCheck = append(toCheck, inserts...)
		if checkUpdates {
			for _, u := range updates {
				toCheck = append(toCheck, u.newRow)
			}
		}
		for _, row := range toCheck {
			probe, ok, err := buildFkProbe(fk, parent, parentColls, row, fk.Columns)
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				// A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
				if fkMatchFullViolated(fk, row) {
					if err := db.fkChildCheck(relation, table.Columns, fk, fkProbe{}, false, row, fkTemp); err != nil {
						return 0, nil, err
					}
				}
				continue
			}
			if _, inBatch := batch[string(probe.bytes)]; inBatch {
				continue
			}
			if err := db.fkChildCheck(relation, table.Columns, fk, probe, true, row, fkTemp); err != nil {
				return 0, nil, err
			}
		}
	}

	// Parent-side validation/actions for DO UPDATE run after phase 2, like ordinary UPDATE — a
	// re-keyed row's references follow its key change as a re-keying UPDATE's do (constraints.md
	// §6.5).
	fkUpdates := make([]fkUpdateTransition, len(updates))
	for i := range updates {
		fkUpdates[i] = fkUpdateTransition{newRow: updates[i].newRow, oldRow: updates[i].oldRow}
	}

	// Meter the disposition-plan compression attempts (value_compress, cost.md §3) for the
	// inserted + updated rows; enforce the ceiling BEFORE phase 2 writes (all-or-nothing).
	var cunits int64
	placeholder := make([]byte, 8)
	for _, row := range inserts {
		kb := placeholder
		if len(pk) > 0 {
			k, err := encodePkKey(store.colTypes, pk, colls, row)
			if err != nil {
				return 0, nil, err
			}
			kb = k
		}
		cunits += int64(store.WriteCompressUnits(kb, row))
	}
	for _, u := range updates {
		cunits += int64(store.WriteCompressUnits(u.newKey, u.newRow))
	}
	meter.Charge(costs.RowWrite*int64(len(inserts)+len(updates)) + costs.ValueCompress*cunits)
	if err := meter.Checkpoint(); err != nil {
		return 0, nil, err
	}

	// RETURNING (grammar.md §32): project the affected rows — inserts (old side all-NULL) then
	// updates (old side the pre-update existing row) — after all validation, before any write.
	var returned [][]Value
	if returning != nil {
		nullRow := make(storedRow, n)
		for i := range nullRow {
			nullRow[i] = NullValue()
		}
		prows := make([]storedRow, 0, len(inserts)+len(updates))
		olds := make([]storedRow, 0, len(inserts)+len(updates))
		for _, row := range inserts {
			prows = append(prows, row)
			olds = append(olds, nullRow)
		}
		for _, u := range updates {
			prows = append(prows, u.newRow)
			olds = append(olds, u.oldRow)
		}
		var err error
		if returned, err = db.projectReturning(returning, prows, olds, params, ctes, meter); err != nil {
			return 0, nil, err
		}
	}

	affected := int64(len(inserts) + len(updates))

	// Precompute all secondary-index entries in a &db pass BEFORE the writes (evaluating every
	// expression key — an error aborts before any write): each inserted row's entry PREFIXES
	// (empty suffix; phase 2 appends its storage key — the rowid is allocated there) and each
	// updated row's old/new entry sets (keys already known).
	insertPrefixes := make([][][][]byte, len(inserts))
	for i, row := range inserts {
		rp := make([][][]byte, len(rindexes))
		for k := range rindexes {
			eks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], nil, row)
			if err != nil {
				return 0, nil, err
			}
			rp[k] = eks
		}
		insertPrefixes[i] = rp
	}
	indexMoves := make([][]indexMove, len(table.Indexes))
	for _, u := range updates {
		for k := range rindexes {
			oldEks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], u.key, u.oldRow)
			if err != nil {
				return 0, nil, err
			}
			// A re-keyed row moves EVERY entry (the storage-key suffix changed); otherwise only the
			// entries whose indexed values changed move.
			newEks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], u.newKey, u.newRow)
			if err != nil {
				return 0, nil, err
			}
			removals, insertions := indexChanges(oldEks, newEks)
			if len(removals) > 0 || len(insertions) > 0 {
				indexMoves[k] = append(indexMoves[k], indexMove{removals: removals, insertions: insertions, oldLen: len(u.key), newLen: len(u.newKey)})
			}
		}
	}

	// Phase 2 — every row validated. Insert the new rows (rowid alloc for a no-PK table; append
	// each row's storage key to its precomputed entry prefixes), then replace the updated rows.
	// When an update re-keys its row (upsert.md §3/§5), every updated row's OLD key is vacated
	// first and its new key placed after the inserts — the re-keying UPDATE's two-pass, since an
	// insert or a moved row may land on a key another moved row vacates; each index likewise
	// removes every moved entry before adding any.
	if rekeyed {
		for _, u := range updates {
			if _, err := store.Remove(u.key); err != nil {
				return 0, nil, err
			}
		}
	}
	indexAdds := make([][]indexEntry, len(table.Indexes))
	for i, row := range inserts {
		var key []byte
		if len(pk) > 0 {
			k, err := encodePkKey(store.colTypes, pk, colls, row)
			if err != nil {
				return 0, nil, err
			}
			key = k
		} else {
			key = encodeInt(scalarInt64, store.AllocRowid())
		}
		for k := range table.Indexes {
			for _, p := range insertPrefixes[i][k] {
				ek := append(append([]byte{}, p...), key...)
				indexAdds[k] = append(indexAdds[k], indexEntry{ek, len(key)})
			}
		}
		ok, err := store.Insert(key, row)
		if err != nil {
			return 0, nil, err
		}
		if !ok {
			// Reachable only under the writable-CTE read pin (writable-cte.md §7), as for INSERT:
			// phase 1's end-state check caught every in-statement duplicate.
			return 0, nil, newUniqueViolation(relation, pkeyName(relation))
		}
	}
	if rekeyed {
		for _, u := range updates {
			ok, err := store.Insert(u.newKey, u.newRow)
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				// A cross-sub-statement collision under the read pin (as above).
				return 0, nil, newUniqueViolation(relation, pkeyName(relation))
			}
		}
	} else {
		for _, u := range updates {
			if err := store.Replace(u.key, u.newRow); err != nil {
				return 0, nil, err
			}
		}
	}
	for k, def := range table.Indexes {
		istore := db.writeIndexStoreScoped(dbScope, table.Name, def.Name)
		// collision reports an index-entry insert that found its key taken: under a re-key a
		// cross-sub-statement collision (the read pin, as above); otherwise impossible.
		collision := func() error {
			if rekeyed {
				return newUniqueViolation(relation, def.Name)
			}
			return newError(DataCorrupted, "index entry keys are unique (storage-key suffix)")
		}
		if rekeyed {
			for _, mv := range indexMoves[k] {
				for _, oldEk := range mv.removals {
					if _, err := indexEntryRemove(istore, def.Kind, oldEk, mv.oldLen, meter); err != nil {
						return 0, nil, err
					}
				}
			}
		}
		for _, ek := range indexAdds[k] {
			inserted, err := indexEntryInsert(istore, def.Kind, ek.key, ek.skeyLen, meter)
			if err != nil {
				return 0, nil, err
			}
			if !inserted {
				return 0, nil, collision()
			}
		}
		for _, mv := range indexMoves[k] {
			if !rekeyed {
				for _, oldEk := range mv.removals {
					if _, err := indexEntryRemove(istore, def.Kind, oldEk, mv.oldLen, meter); err != nil {
						return 0, nil, err
					}
				}
			}
			for _, newEk := range mv.insertions {
				inserted, err := indexEntryInsert(istore, def.Kind, newEk, mv.newLen, meter)
				if err != nil {
					return 0, nil, err
				}
				if !inserted {
					return 0, nil, collision()
				}
			}
		}
	}
	if err := db.syncPendingWrites(meter); err != nil {
		return 0, nil, err
	}
	fkTemp, hasFKs := db.fkDomain(dbScope, table.Name)
	if err := db.applyFkUpdateActions(table, fkUpdates, meter, fkTemp, hasFKs); err != nil {
		return 0, nil, err
	}
	return affected, returned, nil
}

// assignedColumn is the ordinal of the column a SET target names. The first name of a dotted target is
// a column and the next its field (grammar.md §64): no such column is 42703, a field of a column whose
// type is not composite 42804, and assigning to a field of a composite one is not supported.
func assignedColumn(table *catTable, a assignment) (int, error) {
	idx := table.ColumnIndex(a.Column)
	var err *EngineError
	switch {
	case idx < 0:
		err = newError(UndefinedColumn, "column does not exist: "+a.Column)
	case a.Field == "":
		return idx, nil
	case !table.Columns[idx].Type.IsComposite():
		err = newError(DatatypeMismatch, fmt.Sprintf("cannot assign to field \"%s\" of column \"%s\" because its type %s is not a composite type",
			a.Field, a.Column, table.Columns[idx].Type.CanonicalName()))
	default:
		err = newError(FeatureNotSupported, "assigning to a field of column "+a.Column+" is not supported")
	}
	return 0, err.withPosition(int32(a.Pos))
}

// defaultOrNull is the column's stored default value, or a NULL value when it has none —
// the candidate for an omitted column or a DEFAULT keyword slot (constraints.md §2).
func defaultOrNull(col catColumn) Value {
	if col.Default != nil {
		return *col.Default
	}
	return NullValue()
}

// resolveReturning resolves a RETURNING item list against the target table's one-relation
// scope (grammar.md §32): aggregates are 42803 (the non-collecting aggCtx), subqueries
// resolve (and may correlate against the returned row), output names follow §8. Returns the
// projection nodes and names; the item types have no consumer.
// The scope is the RETURNING scope (returningScope — the table at offset 0 plus the
// old/new qualifier-only pseudo-relations over the [base | other] projection row, as versions
// says). alias is the target's alias (upsert.md §5, grammar.md §64), which
// replaces its label.
func (db *engine) resolveReturning(table *catTable, returning returningClause, versions rowVersions, ctes []*cteBinding, ptypes *paramTypes, vw *viewWrite, alias *string) ([]*rExpr, []string, []string, error) {
	s, err := returningScope(db, table, versions, &returning, vw, alias)
	if err != nil {
		return nil, nil, nil, err
	}
	s.ctes = ctes
	nodes, names, types, _, _, err := resolveProjections(s, returning.Items, &aggCtx{collecting: false}, ptypes)
	if err != nil {
		return nil, nil, nil, err
	}
	// A RETURNING list folds like a select list (planner.md §3.7).
	for _, n := range nodes {
		foldConstants(s, n)
	}
	return nodes, names, typeNames(types), nil
}

// projectReturning evaluates a resolved RETURNING projection over the affected rows
// (grammar.md §32, cost.md §3): per returned row, guard the ceiling, charge one
// row_produced, then evaluate each item — metered expression work, exactly a SELECT's
// projection (a correlated subquery re-runs here, its outer reference reading the row being
// returned). Callers run this after all validation and BEFORE any write.
// The evaluation row is the concatenation [base | other] the RETURNING scope resolved
// against: others[i] is the row's opposite version (UPDATE's old rows), nil the all-NULL
// row (INSERT's old side, DELETE's new side).
func (db *engine) projectReturning(nodes []*rExpr, rows []storedRow, others []storedRow, params []Value, ctes cteCtx, meter *costMeter) ([][]Value, error) {
	env := &evalEnv{exec: db, params: params, rng: db.session.statementRng(), ctes: ctes}
	combine := func(i int) storedRow {
		row := rows[i]
		combined := make(storedRow, 0, 2*len(row))
		combined = append(combined, row...)
		if others != nil {
			combined = append(combined, others[i]...)
		} else {
			for range row {
				combined = append(combined, NullValue())
			}
		}
		return combined
	}
	// The written rows are in hand, so the items' host calls prefetch over a window of their
	// [base | other] rows (extensibility.md §4.2.1 "in-hand mutation sites").
	var window *hostRowWindow
	if b := newHostBatch(nodes, db.session.env.hosts); b != nil {
		window = &hostRowWindow{batch: b}
		env.hostBatch = b
	}
	out := make([][]Value, 0, len(rows))
	for i := range rows {
		if err := meter.Step(); err != nil {
			return nil, err
		}
		meter.Charge(costs.RowProduced)
		var combined storedRow
		if window != nil {
			combined = window.setRow(i, len(rows), combine, env, meter)
		} else {
			combined = combine(i)
		}
		vals := make([]Value, 0, len(nodes))
		for _, node := range nodes {
			v, err := node.eval(combined, env, meter)
			if err != nil {
				return nil, err
			}
			vals = append(vals, v)
		}
		if err := meter.admitRow(vals); err != nil { // a RETURNING result row (memory.md §5.1)
			return nil, err
		}
		out = append(out, vals)
	}
	return out, nil
}

// dmlOutcome wraps a DML statement's completion: a query result projecting the returned rows
// when a RETURNING clause was resolved (retNames non-nil — grammar.md §32; zero affected
// rows is an EMPTY query result, never a bare statement), else a bare statement result
// carrying the affected-row count (spec/design/api.md §4).
func dmlOutcome(retNames []string, retTypes []string, returned [][]Value, affected int64, cost int64) outcome {
	if retNames != nil {
		if returned == nil {
			returned = [][]Value{}
		}
		return outcome{Kind: outcomeQuery, ColumnNames: retNames, ColumnTypes: retTypes, Rows: returned, Cost: cost}
	}
	return outcome{Kind: outcomeStatement, Cost: cost, RowsAffected: affected, HasRowsAffected: true}
}

const maxFkActionDepth = 256

type fkUpdateTransition struct {
	newRow storedRow
	oldRow storedRow
}

// fkDeferredCheck is one foreign-key check saved for later. A parent-side entry is an inbound NO
// ACTION/RESTRICT probe saved until every generated write in the recursive closure has finished;
// update is true when the old parent key may have been restored by a later action and must be
// re-probed before checking the child. Inside a data-modifying WITH every check — child-side
// existence and MATCH FULL included — waits for the end of the whole statement (writable-cte.md §7).
type fkDeferredCheck struct {
	parent     *catTable
	childTable string
	fk         foreignKey
	probe      fkProbe
	values     []Value // the parent tuple in FK slot order, for the child-key reverse probe
	update     bool
	temp       bool // the FK's domain (session-local temp or main — temp-tables.md §8)
	// child marks a child row's existence check (constraints.md §6.4); probeOK is false when
	// MATCH FULL rejects the row's partly-NULL tuple (§6.3).
	child    bool
	relation string
	columns  []catColumn
	row      storedRow
	probeOK  bool
}

// runFkActionUpdate/Delete execute generated work through the ordinary DML pipeline. The nested
// meter live-charges the shared lifetime counter; its statement total is folded into the caller
// without charging lifetime twice.
func (db *engine) runFkActionUpdate(stmt *update, params []Value, meter *costMeter) error {
	if err := meter.Checkpoint(); err != nil {
		return err
	}
	if db.session.fkActionDepth >= maxFkActionDepth {
		return newError(StatementTooComplex, fmt.Sprintf(
			"referential action depth exceeds the maximum of %d", maxFkActionDepth,
		))
	}
	savedLimit := db.session.maxCost
	if savedLimit > 0 {
		db.session.maxCost = savedLimit - meter.Accrued
	} else {
		db.session.maxCost = 0
	}
	db.session.fkActionDepth++
	out, err := db.executeUpdate(stmt, params, cteCtx{})
	db.session.fkActionDepth--
	db.session.maxCost = savedLimit
	if err != nil {
		return err
	}
	meter.Accrued += out.Cost
	return meter.Checkpoint()
}

func (db *engine) runFkActionDelete(stmt *deleteStmt, params []Value, meter *costMeter) error {
	if err := meter.Checkpoint(); err != nil {
		return err
	}
	if db.session.fkActionDepth >= maxFkActionDepth {
		return newError(StatementTooComplex, fmt.Sprintf(
			"referential action depth exceeds the maximum of %d", maxFkActionDepth,
		))
	}
	savedLimit := db.session.maxCost
	if savedLimit > 0 {
		db.session.maxCost = savedLimit - meter.Accrued
	} else {
		db.session.maxCost = 0
	}
	db.session.fkActionDepth++
	out, err := db.executeDelete(stmt, params, cteCtx{})
	db.session.fkActionDepth--
	db.session.maxCost = savedLimit
	if err != nil {
		return err
	}
	meter.Accrued += out.Cost
	return meter.Checkpoint()
}

// fkActionScope is the qualifier a generated action names its child with: the FK's own domain
// (temp-tables.md §8).
func fkActionScope(temp bool) *string {
	scope := "main"
	if temp {
		scope = "temp"
	}
	return &scope
}

func (db *engine) runFkDeleteAction(parent, child *catTable, fk *foreignKey, oldTuples [][]Value, temp bool, meter *costMeter) error {
	if len(oldTuples) == 0 {
		return nil
	}
	target, err := db.newFkKeyedTarget(parent, fk, oldTuples, nil, temp)
	if err != nil {
		return err
	}
	scope := fkActionScope(temp)
	switch fk.OnDelete {
	case fkCascade:
		return db.runFkActionDelete(&deleteStmt{Table: child.Name, DB: scope, fkTarget: target}, nil, meter)
	case fkSetNull, fkSetDefault:
		assignments := make([]assignment, 0, len(fk.Columns))
		for _, column := range fk.Columns {
			assignments = append(assignments, assignment{
				Column: child.Columns[column].Name, IsDefault: fk.OnDelete == fkSetDefault,
				Value: exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}},
			})
		}
		return db.runFkActionUpdate(&update{Table: child.Name, DB: scope, Assignments: assignments, fkTarget: target}, nil, meter)
	default:
		return nil
	}
}

func (db *engine) runFkUpdateAction(parent, child *catTable, fk *foreignKey, transitions [][2][]Value, temp bool, meter *costMeter) error {
	if len(transitions) == 0 {
		return nil
	}
	oldTuples := make([][]Value, len(transitions))
	var newTuples [][]Value
	if fk.OnUpdate == fkCascade {
		newTuples = make([][]Value, len(transitions))
	}
	for i := range transitions {
		oldTuples[i] = transitions[i][0]
		if newTuples != nil {
			newTuples[i] = transitions[i][1]
		}
	}
	assignments := make([]assignment, 0, len(fk.Columns))
	switch fk.OnUpdate {
	case fkCascade:
		// Each assignment is a placeholder self-reference; executeUpdate substitutes the row's
		// mapped new value before coercion and validation (constraints.md §6.6 "Keyed target").
		for _, column := range fk.Columns {
			assignments = append(assignments, assignment{
				Column: child.Columns[column].Name,
				Value:  exprNode{Kind: exprColumn, Column: child.Columns[column].Name},
			})
		}
	case fkSetNull, fkSetDefault:
		for _, column := range fk.Columns {
			assignments = append(assignments, assignment{
				Column: child.Columns[column].Name, IsDefault: fk.OnUpdate == fkSetDefault,
				Value: exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}},
			})
		}
	default:
		return nil
	}
	target, err := db.newFkKeyedTarget(parent, fk, oldTuples, newTuples, temp)
	if err != nil {
		return err
	}
	return db.runFkActionUpdate(&update{Table: child.Name, DB: fkActionScope(temp), Assignments: assignments, fkTarget: target}, nil, meter)
}

// fkTupleValues copies a parent row's referenced tuple in FK slot order.
func fkTupleValues(row storedRow, refColumns []int) []Value {
	tuple := make([]Value, len(refColumns))
	for i, column := range refColumns {
		tuple[i] = row[column]
	}
	return tuple
}

// flushFkDeferredChecks validates the complete recursive closure. The queue order is the
// deterministic depth-first action visitation order; no check can enqueue more work.
func (db *engine) flushFkDeferredChecks(meter *costMeter) error {
	for i := range db.session.fkDeferredChecks {
		check := &db.session.fkDeferredChecks[i]
		if check.child {
			if err := db.fkChildVerdict(check.relation, check.columns, &check.fk, check.probe, check.probeOK, check.row, check.temp); err != nil {
				return err
			}
			continue
		}
		if check.update {
			present, err := db.fkProbeHits(check.probe, check.parent.Name, check.temp)
			if err != nil {
				return err
			}
			if present {
				continue
			}
		}
		referenced, err := db.fkChildReferences(check.childTable, &check.fk, check.parent, check.values, check.probe.bytes, check.temp, meter)
		if err != nil {
			return err
		}
		if referenced {
			return newFKViolationDelete(check.parent.Name, check.fk.Name, check.childTable).
				withDetail(db.fkParentDetail(check.parent, &check.fk, check.childTable, check.values))
		}
	}
	return nil
}

// applyFkDeleteActions runs generated write actions first, then validates NO ACTION/RESTRICT
// against the resulting action closure. Generated work temporarily sees the working snapshot even
// when the originating statement belongs to a writable CTE.
func (db *engine) applyFkDeleteActions(parent *catTable, rows []storedRow, meter *costMeter, temp, hasFKs bool) (err error) {
	if len(rows) == 0 {
		return nil
	}
	if !hasFKs {
		return nil // an attached-database table has no foreign keys (attached-databases.md §8)
	}
	// Inside a data-modifying WITH the checks wait for the end of the whole statement
	// (writable-cte.md §7); otherwise the outermost closure settles them.
	root := db.session.fkActionDepth == 0 && !db.session.fkStatementDefer
	if root {
		if len(db.session.fkDeferredChecks) != 0 {
			panic("foreign-key deferred-check queue leaked across statements")
		}
		defer func() { db.session.fkDeferredChecks = nil }()
	}
	savedPin := db.session.readPin
	db.session.readPin = nil
	defer func() { db.session.readPin = savedPin }()
	referencers := db.fkReferencers(parent.Name, temp)
	parentColls := db.columnCollations(parent.Columns)
	for i := range referencers {
		r := &referencers[i]
		if r.fk.OnDelete == fkNoAction || r.fk.OnDelete == fkRestrict {
			continue
		}
		child, ok := db.fkSnap(temp).table(r.childTable)
		if !ok {
			return newError(DataCorrupted, "foreign-key child exists")
		}
		var oldTuples [][]Value
		for _, row := range rows {
			if _, ok, probeErr := buildFkProbe(&r.fk, parent, parentColls, row, r.fk.RefColumns); probeErr != nil {
				return probeErr
			} else if ok {
				tuple := make([]Value, len(r.fk.RefColumns))
				for j, column := range r.fk.RefColumns {
					tuple[j] = row[column]
				}
				oldTuples = append(oldTuples, tuple)
			}
		}
		if err := db.runFkDeleteAction(parent, child, &r.fk, oldTuples, temp, meter); err != nil {
			return err
		}
	}
	for i := range referencers {
		r := &referencers[i]
		if r.fk.OnDelete != fkNoAction && r.fk.OnDelete != fkRestrict {
			continue
		}
		for _, row := range rows {
			probe, ok, err := buildFkProbe(&r.fk, parent, parentColls, row, r.fk.RefColumns)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			db.session.fkDeferredChecks = append(db.session.fkDeferredChecks, fkDeferredCheck{
				parent: parent, childTable: r.childTable, fk: r.fk, probe: probe,
				values: fkTupleValues(row, r.fk.RefColumns), temp: temp,
			})
		}
	}
	if root {
		return db.flushFkDeferredChecks(meter)
	}
	return nil
}

func (db *engine) applyFkUpdateActions(parent *catTable, updates []fkUpdateTransition, meter *costMeter, temp, hasFKs bool) (err error) {
	if len(updates) == 0 {
		return nil
	}
	if !hasFKs {
		return nil // an attached-database table has no foreign keys (attached-databases.md §8)
	}
	// Inside a data-modifying WITH the checks wait for the end of the whole statement
	// (writable-cte.md §7); otherwise the outermost closure settles them.
	root := db.session.fkActionDepth == 0 && !db.session.fkStatementDefer
	if root {
		if len(db.session.fkDeferredChecks) != 0 {
			panic("foreign-key deferred-check queue leaked across statements")
		}
		defer func() { db.session.fkDeferredChecks = nil }()
	}
	savedPin := db.session.readPin
	db.session.readPin = nil
	defer func() { db.session.readPin = savedPin }()
	referencers := db.fkReferencers(parent.Name, temp)
	parentColls := db.columnCollations(parent.Columns)
	for i := range referencers {
		r := &referencers[i]
		if r.fk.OnUpdate == fkNoAction || r.fk.OnUpdate == fkRestrict {
			continue
		}
		child, ok := db.fkSnap(temp).table(r.childTable)
		if !ok {
			return newError(DataCorrupted, "foreign-key child exists")
		}
		var transitions [][2][]Value
		for _, u := range updates {
			oldProbe, ok, err := buildFkProbe(&r.fk, parent, parentColls, u.oldRow, r.fk.RefColumns)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			newProbe, newOK, err := buildFkProbe(&r.fk, parent, parentColls, u.newRow, r.fk.RefColumns)
			if err != nil {
				return err
			}
			if newOK && bytes.Equal(newProbe.bytes, oldProbe.bytes) {
				continue
			}
			var transition [2][]Value
			transition[0] = make([]Value, len(r.fk.RefColumns))
			transition[1] = make([]Value, len(r.fk.RefColumns))
			for j, column := range r.fk.RefColumns {
				transition[0][j] = u.oldRow[column]
				transition[1][j] = u.newRow[column]
			}
			transitions = append(transitions, transition)
		}
		if err := db.runFkUpdateAction(parent, child, &r.fk, transitions, temp, meter); err != nil {
			return err
		}
	}
	for i := range referencers {
		r := &referencers[i]
		if r.fk.OnUpdate != fkNoAction && r.fk.OnUpdate != fkRestrict {
			continue
		}
		for _, u := range updates {
			oldProbe, ok, err := buildFkProbe(&r.fk, parent, parentColls, u.oldRow, r.fk.RefColumns)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			newProbe, newOK, err := buildFkProbe(&r.fk, parent, parentColls, u.newRow, r.fk.RefColumns)
			if err != nil {
				return err
			}
			if newOK && bytes.Equal(newProbe.bytes, oldProbe.bytes) {
				continue
			}
			db.session.fkDeferredChecks = append(db.session.fkDeferredChecks, fkDeferredCheck{
				parent: parent, childTable: r.childTable, fk: r.fk, probe: oldProbe,
				values: fkTupleValues(u.oldRow, r.fk.RefColumns), update: true, temp: temp,
			})
		}
	}
	if root {
		return db.flushFkDeferredChecks(meter)
	}
	return nil
}

// executeDelete analyzes and runs a DELETE: resolve the table and optional predicate,
// collect the keys of matching rows (only a TRUE predicate matches — Kleene), then
// remove them. No WHERE deletes every row. Keys are collected before mutating so the
// map is not modified while iterating.
func (db *engine) executeDelete(del *deleteStmt, params []Value, ctx cteCtx) (outcome, error) {
	// The error names the target's database (spec/design/error-fields.md §12).
	target := del.DB
	out, err := db.executeDeleteTarget(del, params, ctx)
	if err != nil {
		return out, db.stampDatabase(target, err)
	}
	return out, nil
}

func (db *engine) executeDeleteTarget(del *deleteStmt, params []Value, ctx cteCtx) (outcome, error) {
	// The statement resolves before its values are bound; a subquery plan that read one restarts the
	// statement with the values visible (estimator.md §6.1).
	planning := db.beginPlanning()
	defer planning.end()
	original := del
	// A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
	// checked by NAME before qualifier validation (the built-in resolves in every database).
	if err := checkCatalogRelWrite(del.Table); err != nil {
		return outcome{}, err
	}
	// A write to a READ-ONLY host attachment is 25006 before any I/O — checked BEFORE the qualifier
	// existence gate so a read-only attachment refuses the write deterministically (attached-databases.md §4).
	if err := db.checkAttachmentWritable(del.DB); err != nil {
		return outcome{}, err
	}
	// A write through an updatable view deletes from its base table (views.md §15); a view that is
	// not updatable is 55000.
	del, vw, err := db.rewriteDeleteTarget(del)
	if err != nil {
		return outcome{}, err
	}
	if err := db.checkTableQualifier(del.DB, del.Table); err != nil { // attached-databases.md §3
		return outcome{}, atTarget(err, del.TablePos)
	}
	table, ok := db.lkpTableScoped(del.DB, del.Table) // scope-aware temp-first (temp-tables.md §3)
	if !ok {
		return outcome{}, newError(UndefinedTable, "table does not exist: "+del.Table).withPosition(int32(del.TablePos))
	}
	// Refuse the write if any collated key is version-skewed (slice 2d, collation.md §12, XX002): a
	// DELETE must locate + remove a stored key, which a skewed encoding cannot match.
	if err := db.ensureCollationsWritable(table.Columns); err != nil {
		return outcome{}, err
	}
	// Per-column frozen collations for the collated text key form (§2.12) — indexes both the FK
	// parent-side probe (parent is this table) and the index-entry path.
	colls := db.columnCollations(table.Columns)
	// DELETE is single-table; resolve its WHERE against a one-relation scope. The RETURNING
	// projection resolves after it (PostgreSQL's analysis order), against the same scope
	// (grammar.md §32). The statement's CTE bindings (writable-cte.md) are visible so a WHERE /
	// RETURNING sublink may reference an earlier CTE.
	s := writeTargetScope(db, table, vw, del.Alias)
	s.ctes = ctx.bindings
	ptypes := &paramTypes{}
	filter, err := db.resolveWriteFilter(s, table, vw, del.Filter, ptypes)
	if err != nil {
		return outcome{}, err
	}
	var retNodes []*rExpr
	var retNames []string
	var retTypes []string
	if del.Returning != nil {
		var rerr error
		if retNodes, retNames, retTypes, rerr = db.resolveReturning(table, *del.Returning, deleteVersions, ctx.bindings, ptypes, vw, del.Alias); rerr != nil {
			return outcome{}, rerr
		}
	}
	bound, err := db.bindPartParams(params, ptypes)
	if err != nil {
		return outcome{}, err
	}
	// From here the target scan is planned with the bound values (the custom plan).
	if planning.bind(bound) {
		var out outcome
		err := db.restartPlanning(bound, func() (err error) {
			out, err = db.executeDelete(original, params, ctx)
			return err
		})
		return out, err
	}

	// Fold globally-uncorrelated WHERE subqueries once (their cost is added a single time —
	// spec/design/grammar.md §26, cost.md §3); a correlated one stays and re-runs per row via the
	// per-row outer environment below (it pushes the current row, so `target.col` reads it). The
	// uncorrelated execution reads the pre-DELETE snapshot (keys are collected before mutating).
	// Each scanned row and each filter evaluation accrues cost (CLAUDE.md §13; cost.md §3).
	meter := db.session.newMeter()
	// The stage-2 contradiction proof (planner.md §3.1) reads the resolved WHERE before folding, as
	// SELECT's plan-time proof and DML EXPLAIN do: a folded subquery value never feeds it.
	contradiction := whereContradicts(filter)
	if filter != nil {
		if err := db.foldUncorrelatedInFilter(filter, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	// Uncorrelated subqueries in the RETURNING list fold once (cost.md §3), reading the
	// pre-statement snapshot (grammar.md §32).
	for _, node := range retNodes {
		if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	env := &evalEnv{exec: db, params: bound, rng: db.session.statementRng(), ctes: ctx}
	// The scan reads the pin (readSnap) — under the writable-CTE read pin (writable-cte.md §2) a
	// DELETE sees the PRE-statement rows, not an earlier sub-statement's table writes; phase 2 below
	// writes into working. readSnap == working for an ordinary DELETE, so the scan is unchanged there.
	store := db.lkpStoreScoped(del.DB, del.Table)
	writeStore := db.writeStoreScoped(del.DB, del.Table)
	// matched collects (key, row) pairs before mutating; the rows feed phase 2's
	// index-entry removal (indexed columns are fixed-width and always resident).
	type matchedRow struct {
		key []byte
		row storedRow
	}
	var matched []matchedRow
	// DELETE's touched set (cost.md §3): the filter's columns plus the RETURNING items'
	// OLD-side references — a returned old value is a logical read of the dropped row,
	// while a new.col is the constant NULL row and reads nothing. The RETURNING mask spans
	// the [base | other] projection row (2 x ncols); only the base (old) half maps back to
	// storage. A bare DELETE still charges no chain/decompress units at all.
	mask := make([]bool, len(table.Columns))
	collectTouched(filter, 0, mask)
	if retNodes != nil {
		retMask := make([]bool, 2*len(table.Columns))
		for _, node := range retNodes {
			collectTouched(node, 0, retMask)
		}
		for i := range mask {
			mask[i] = mask[i] || retMask[i]
		}
	}
	// A generated action's keyed target reads the FK columns for its membership test (§6.11).
	if del.fkTarget != nil {
		for _, column := range del.fkTarget.fk.Columns {
			mask[column] = true
		}
	}
	// Plan and execute the target scan through the shared mutation access-path seam. The plan is
	// selected after uncorrelated folding, matching the old inline detector timing; the batch keeps
	// storage keys for phase 2 and reports the same up-front units as before. A generated action
	// gathers its keyed target instead (constraints.md §6.6).
	scanBefore := meter.Accrued
	var batch mutationScanBatch
	if del.fkTarget != nil {
		batch, err = db.fkKeyedScan(del.fkTarget, del.Table, mask)
	} else {
		batch, err = db.executeMutationScan(db.planMutationScan(del.DB, table, filter, contradiction), del.Table, bound, env, meter, mask)
	}
	if err != nil {
		return outcome{}, err
	}
	scanActual := meter.Accrued - scanBefore
	if batch.empty {
		db.explainActual.mutationScan(del.Table, filter, scanActual, scanActual, 0, 0)
		return dmlOutcome(retNames, retTypes, nil, 0, meter.Accrued), nil
	}
	entries, overlap, slabs := batch.entries, batch.pages, batch.slabs
	blockCost := costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(batch.fetches)
	meter.Charge(blockCost)
	scanActual += blockCost
	filterActual := scanActual
	for _, e := range entries {
		if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned row (CLAUDE.md §13)
			return outcome{}, err
		}
		meter.Charge(costs.StorageRowRead)
		scanActual += costs.StorageRowRead
		filterActual += costs.StorageRowRead
		// Materialize the filter's columns if the lazy load left them unfetched — exactly the
		// touched set the block above charged (large-values.md §14).
		row, err := store.resolveColumns(e.Row, mask)
		if err != nil {
			return outcome{}, err
		}
		keep := true
		if filter != nil {
			beforeFilter := meter.Accrued
			k, err := filter.evalFilter(row, env, meter)
			if err != nil {
				return outcome{}, err
			}
			filterActual += meter.Accrued - beforeFilter
			keep = k
		}
		if del.fkTarget != nil {
			if _, keep, err = del.fkTarget.match(row); err != nil {
				return outcome{}, err
			}
		}
		if keep {
			// The FK parent-side probe + index-entry removal below read this row's key/index columns
			// directly; resolve its inline-deferred values (lazy-record.md §5b — a key column is
			// always inline, so cost-free) so those paths see resident values.
			row, err = store.resolveInlineColumns(row)
			if err != nil {
				return outcome{}, err
			}
			matched = append(matched, matchedRow{key: e.Key, row: row})
		}
	}
	db.explainActual.mutationScan(del.Table, filter, scanActual, filterActual, len(entries), len(matched))

	// Parent-side validation and generated referential actions run after phase 2 against the
	// action-closure state. `table` is the catalog snapshot defining the deleted values.

	// The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the matched rows'
	// OLD values before anything is removed — subqueries in the list read the pre-statement
	// snapshot, and a 54P01 here deletes nothing (all-or-nothing).
	var returned [][]Value
	if retNodes != nil {
		prows := make([]storedRow, len(matched))
		for i := range matched {
			prows[i] = matched[i].row
		}
		if returned, err = db.projectReturning(retNodes, prows, nil, bound, ctx, meter); err != nil {
			return outcome{}, err
		}
	}
	// Precompute the entries to remove for each index in a &db pass (evaluating any expression key
	// against the stored row), BEFORE the removals below. Resolve the table's indexes once.
	// toRemove[k] is index k's entries (rindexes order = table.Indexes order).
	rindexes, err := db.resolveTableIndexes(table)
	if err != nil {
		return outcome{}, err
	}
	toRemove := make([][]indexEntry, len(rindexes))
	for k := range rindexes {
		for _, m := range matched {
			eks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], m.key, m.row)
			if err != nil {
				return outcome{}, err
			}
			for _, ek := range eks {
				toRemove[k] = append(toRemove[k], indexEntry{ek, len(m.key)})
			}
		}
	}
	// Phase 2: remove the rows, then their secondary-index entries (indexes.md §4).
	// Writes land in working (writeStore), even when the scan above read the pin.
	meter.Charge(costs.RowWrite * int64(len(matched)))
	if err := meter.Checkpoint(); err != nil {
		return outcome{}, err
	}
	if err := writeStore.removeKeys(len(matched), func(i int) []byte { return matched[i].key }, meter); err != nil {
		return outcome{}, err
	}
	for k, def := range table.Indexes {
		istore := db.writeIndexStoreScoped(del.DB, table.Name, def.Name)
		if def.Kind == indexBtree {
			entries := toRemove[k]
			if err := istore.removeKeys(len(entries), func(i int) []byte { return entries[i].key }, meter); err != nil {
				return outcome{}, err
			}
			continue
		}
		if def.Kind == indexGin && len(toRemove[k]) >= ginBatchMin {
			if _, err := ginEditEntries(istore, toRemove[k], false, meter); err != nil {
				return outcome{}, err
			}
			continue
		}
		for _, ek := range toRemove[k] {
			if _, err := indexEntryRemove(istore, def.Kind, ek.key, ek.skeyLen, meter); err != nil {
				return outcome{}, err
			}
		}
	}
	if err := db.syncPendingWrites(meter); err != nil {
		return outcome{}, err
	}
	if len(matched) > 0 {
		db.markEstimatorMutation(del.DB, del.Table)
	}
	deletedRows := make([]storedRow, len(matched))
	for i := range matched {
		deletedRows[i] = matched[i].row
	}
	fkTemp, hasFKs := db.fkDomain(del.DB, del.Table)
	if err := db.applyFkDeleteActions(table, deletedRows, meter, fkTemp, hasFKs); err != nil {
		return outcome{}, err
	}
	return dmlOutcome(retNames, retTypes, returned, int64(len(matched)), meter.Accrued), nil
}

// executeUpdate analyzes and runs an UPDATE. Two-phase / all-or-nothing: phase 1
// builds and type-checks every matching row's new values (assignments evaluate
// against the old row, so `SET a = b, b = a` swaps); a 22003/23502 aborts with no
// writes. Phase 2 applies. Assigning a PRIMARY KEY column traps 0A000 (the storage
// key must not change this slice); a duplicate target column traps 42701. No WHERE
// updates every row.
func (db *engine) executeUpdate(upd *update, params []Value, ctx cteCtx) (outcome, error) {
	// The error names the target's database (spec/design/error-fields.md §12).
	target := upd.DB
	out, err := db.executeUpdateTarget(upd, params, ctx)
	if err != nil {
		return out, db.stampDatabase(target, err)
	}
	return out, nil
}

func (db *engine) executeUpdateTarget(upd *update, params []Value, ctx cteCtx) (outcome, error) {
	// As DELETE: resolve probing, then plan the target scan with the bound values.
	planning := db.beginPlanning()
	defer planning.end()
	original := upd
	// A catalog relation is read-only (introspection.md §5): a DML target naming one is 42809,
	// checked by NAME before qualifier validation (the built-in resolves in every database).
	if err := checkCatalogRelWrite(upd.Table); err != nil {
		return outcome{}, err
	}
	// A write to a READ-ONLY host attachment is 25006 before any I/O — checked BEFORE the qualifier
	// existence gate so a read-only attachment refuses the write deterministically (attached-databases.md §4).
	if err := db.checkAttachmentWritable(upd.DB); err != nil {
		return outcome{}, err
	}
	// A write through an updatable view updates its base table (views.md §15); a view that is not
	// updatable is 55000.
	upd, vw, err := db.rewriteUpdateTarget(upd)
	if err != nil {
		return outcome{}, err
	}
	if err := db.checkTableQualifier(upd.DB, upd.Table); err != nil { // attached-databases.md §3
		return outcome{}, atTarget(err, upd.TablePos)
	}
	table, ok := db.lkpTableScoped(upd.DB, upd.Table) // scope-aware temp-first (temp-tables.md §3)
	if !ok {
		return outcome{}, newError(UndefinedTable, "table does not exist: "+upd.Table).withPosition(int32(upd.TablePos))
	}
	// Refuse the write if any collated key is version-skewed (slice 2d, collation.md §12, XX002): an
	// UPDATE re-encodes + re-places keys, which a skewed encoding would corrupt.
	if err := db.ensureCollationsWritable(table.Columns); err != nil {
		return outcome{}, err
	}
	// Per-column frozen collations for the collated text key form (§2.12) — indexes both the FK
	// probe and the index-entry move path.
	colls := db.columnCollations(table.Columns)
	// Resolve the indexes once (column ordinals + resolved expression keys — indexes.md §4),
	// parallel to table.Indexes; the unique end-state validation and the entry-move computation
	// below evaluate any expression key through it (unmetered).
	rindexes, err := db.resolveTableIndexes(table)
	if err != nil {
		return outcome{}, err
	}
	// UPDATE is single-table; the RHS / WHERE resolve against a one-relation scope so the
	// shared resolver serves it too (a qualified `WHERE t.a` against the sole table is fine). The
	// statement's CTE bindings (writable-cte.md) are visible so a SET / WHERE / RETURNING sublink may
	// reference an earlier CTE.
	s := writeTargetScope(db, table, vw, upd.Alias)
	s.ctes = ctx.bindings
	ptypes := &paramTypes{}

	// Resolve assignments up front (fail fast, deterministic). Assigning a key member is
	// allowed and re-keys the row — the storage key is derived from the PK (constraints.md §3),
	// so a new key is recomputed and the row is moved in phase 2.
	// UPDATE SET col = DEFAULT reuses INSERT's once-per-statement resolution of expression
	// defaults. Constant/no defaults become constant rExpr nodes below, so applying them is free;
	// expression defaults evaluate once per matched row through the UPDATE meter and statement RNG.
	// Only the assigned-DEFAULT columns resolve (spec/design/extensibility.md §7.1.1); an unknown
	// column name is left to the per-assignment 42703 below.
	var defaultExprs []*rExpr
	if slices.ContainsFunc(upd.Assignments, func(a assignment) bool { return a.IsDefault }) {
		need := make([]bool, len(table.Columns))
		for _, a := range upd.Assignments {
			if idx := table.ColumnIndex(a.Column); a.IsDefault && idx >= 0 {
				need[idx] = true
			}
		}
		defaultExprs, err = db.resolveDefaultExprsFor(table, need, &paramTypes{})
		if err != nil {
			return outcome{}, err
		}
	}
	pkMembers := table.PKIndices()
	plans := make([]assignPlan, 0, len(upd.Assignments))
	// SET g = DEFAULT on a stored generated column assigns nothing (generated-columns.md §3.2);
	// its ordinals are kept only for the repeated-assignment check.
	var generatedDefaults []int
	for _, a := range upd.Assignments {
		idx, err := assignedColumn(table, a)
		if err != nil {
			return outcome{}, err
		}
		// A GENERATED ALWAYS identity column can only be set to DEFAULT (sequences.md §13.4).
		// An ordinary assignment is 428C9; DEFAULT is allowed and advances the owned sequence.
		if c := table.Columns[idx].Identity; c != nil && *c == identityAlways && !a.IsDefault {
			return outcome{}, newGeneratedAlwaysUpdate(a.Column)
		}
		// A stored generated column likewise takes only DEFAULT (generated-columns.md §3.2).
		if table.Columns[idx].Generated != nil && !a.IsDefault {
			return outcome{}, generatedUpdateError(a.Column)
		}
		for _, p := range plans {
			if p.idx == idx {
				return outcome{}, newError(DuplicateColumn,
					"column "+a.Column+" assigned more than once")
			}
		}
		if slices.Contains(generatedDefaults, idx) {
			return outcome{}, newError(DuplicateColumn,
				"column "+a.Column+" assigned more than once")
		}
		if table.Columns[idx].Generated != nil {
			generatedDefaults = append(generatedDefaults, idx)
			continue
		}
		col := table.Columns[idx]
		dp, err := s.catalog.columnDomainPlan(&col)
		if err != nil {
			return outcome{}, err
		}
		if a.IsDefault {
			src := defaultExprs[idx]
			if src == nil {
				src = valueToRExpr(defaultOrNull(col))
			}
			plan := assignPlan{
				idx: idx, name: col.Name, typmod: columnTypmod(&col),
				notNull: col.NotNull, source: src, domain: dp,
			}
			if scalar, ok := col.Type.AsScalar(); ok {
				plan.target = scalar
			} else {
				ct := resolveColType(col.Type, s.catalog.readSnap().types, s.catalog.readSnap().enums)
				plan.colType = &ct
			}
			plans = append(plans, plan)
			continue
		}
		if scalar, ok := col.Type.AsScalar(); ok {
			// The RHS is a general expression evaluated against the *old* row; a literal operand
			// adapts to the target column's type. The result must be assignable to the column's
			// family (integer/decimal/text or NULL; never boolean; decimal→int is explicit only).
			colScalar := scalar
			src, err := resolveScalarAssign(s, a.Value, colScalar, a.Column, ptypes)
			if err != nil {
				return outcome{}, err
			}
			plans = append(plans, assignPlan{
				idx: idx, name: col.Name, target: colScalar, typmod: columnTypmod(&col), notNull: col.NotNull, source: src, domain: dp,
			})
		} else {
			// A composite, range, or array column: the RHS adapts (a bare string literal via
			// record_in/range_in/array_in, a bare NULL to the typed NULL) or must resolve to the SAME
			// container type; a ROW(…) coerces field-by-field to a composite (composite.md §12). Stored
			// through coerceForStore (carried on the plan as colType).
			src, err := resolveContainerUpdate(s, col, a.Value, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return outcome{}, err
			}
			ct := resolveColType(col.Type, s.catalog.readSnap().types, s.catalog.readSnap().enums)
			plans = append(plans, assignPlan{
				idx: idx, name: col.Name, typmod: columnTypmod(&col), notNull: col.NotNull, source: src, colType: &ct, domain: dp,
			})
		}
	}
	// The stored generated columns this UPDATE recomputes — those whose expression references a
	// SET target (generated-columns.md §3.2) — resolved once against the table's columns. A
	// recomputed column counts as written below (key, foreign key, carried-value handling).
	setTargets := assignedMask(len(table.Columns), plans)
	var generated []*rExpr
	if need := generatedRecomputeSet(table, setTargets); need != nil {
		if generated, err = db.resolveGeneratedExprs(table, need, ptypes); err != nil {
			return outcome{}, err
		}
	}
	written := make([]bool, len(table.Columns))
	for i := range written {
		written[i] = setTargets[i] || (generated != nil && generated[i] != nil)
	}
	// A re-keying UPDATE assigns at least one key member: each matched row's storage key is
	// recomputed (phase 1) and the row is moved (phase 2). An UPDATE that touches no key member
	// keeps every storage key in place — the in-place fast path (writeStore.Replace).
	pkChanged := len(pkMembers) > 0 && slices.ContainsFunc(pkMembers, func(m int) bool { return written[m] })

	filter, err := db.resolveWriteFilter(s, table, vw, upd.Filter, ptypes)
	if err != nil {
		return outcome{}, err
	}
	// The RETURNING projection resolves last (PostgreSQL's analysis order), against the same
	// one-relation scope; it evaluates each matched row's NEW values (grammar.md §32).
	var retNodes []*rExpr
	var retNames []string
	var retTypes []string
	if upd.Returning != nil {
		var rerr error
		if retNodes, retNames, retTypes, rerr = db.resolveReturning(table, *upd.Returning, updateVersions, ctx.bindings, ptypes, vw, upd.Alias); rerr != nil {
			return outcome{}, rerr
		}
	}
	// The CHECK constraints, resolved once per statement in evaluation (name) order;
	// phase 1 evaluates them on each post-assignment row (constraints.md §4.4).
	checks, err := db.resolveChecks(table)
	if err != nil {
		return outcome{}, err
	}
	// The check-option checks of an UPDATE through a view (views.md §15.6), evaluated on the new rows
	// after the end-state key checks.
	viewChecks, err := db.resolveViewChecks(table, vw)
	if err != nil {
		return outcome{}, err
	}
	// All assignment RHSs + the WHERE + the RETURNING are resolved: finalize + bind before
	// any scan.
	bound, err := db.bindPartParams(params, ptypes)
	if err != nil {
		return outcome{}, err
	}
	if planning.bind(bound) {
		var out outcome
		err := db.restartPlanning(bound, func() (err error) {
			out, err = db.executeUpdate(original, params, ctx)
			return err
		})
		return out, err
	}

	// Fold globally-uncorrelated subqueries (in any assignment RHS or the WHERE) once — their
	// cost is added a single time (grammar.md §26, cost.md §3); a correlated one stays and re-runs
	// per row via the outer environment (which pushes the current OLD row). The uncorrelated
	// execution reads the pre-UPDATE snapshot (phase 1 only reads; phase 2 writes).
	//
	// Phase 1: build + validate every matching row's new values; no writes yet. Each scanned row,
	// the filter, and each assignment RHS accrue cost (the phase-2 writes do not — cost.md §3).
	meter := db.session.newMeter()
	// The stage-2 contradiction proof (planner.md §3.1) reads the resolved WHERE before folding.
	contradiction := whereContradicts(filter)
	for i := range plans {
		if err := db.foldUncorrelatedInRExpr(plans[i].source, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	if filter != nil {
		if err := db.foldUncorrelatedInFilter(filter, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	for _, node := range retNodes {
		if err := db.foldUncorrelatedInRExpr(node, bound, ctx, &meter.Accrued); err != nil {
			return outcome{}, err
		}
	}
	if err := db.foldViewChecks(viewChecks, bound, ctx, meter); err != nil {
		return outcome{}, err
	}
	env := &evalEnv{exec: db, params: bound, rng: db.session.statementRng(), ctes: ctx}
	// The scan + per-row column resolution read the pin (readSnap) — under the writable-CTE read pin
	// (writable-cte.md §2) an UPDATE sees the PRE-statement rows; phase 2 below writes into working.
	// readSnap == working for an ordinary UPDATE, so this is unchanged there.
	store := db.lkpStoreScoped(upd.DB, upd.Table)
	writeStore := db.writeStoreScoped(upd.DB, upd.Table)
	// Each entry is (old key, new key, new row, OLD row) — the old row feeds the index
	// maintenance and the new key the re-keying; for a non-PK UPDATE the new key equals the old.
	type pending struct {
		key    []byte
		newKey []byte
		row    storedRow
		oldRow storedRow
	}
	var updates []pending
	// UPDATE's touched set (cost.md §3): the filter's columns, every assignment SOURCE's, and
	// the RETURNING items' MINUS the assigned columns — an assigned column's returned value is
	// the freshly computed one, not a storage read. The rewrite re-stores an untouched spilled
	// value without logically re-reading it (large-values.md §14).
	mask := make([]bool, len(table.Columns))
	collectTouched(filter, 0, mask)
	for i := range plans {
		collectTouched(plans[i].source, 0, mask)
	}
	// A recomputed generated column reads the columns its expression references; an assigned one's
	// value is the freshly computed one, not a storage read.
	for _, g := range generated {
		if g == nil {
			continue
		}
		gmask := make([]bool, len(table.Columns))
		collectTouched(g, 0, gmask)
		for i := range mask {
			if gmask[i] && !setTargets[i] {
				mask[i] = true
			}
		}
	}
	// A generated action's keyed target reads the FK columns for its membership test (§6.11).
	if upd.fkTarget != nil {
		for _, column := range upd.fkTarget.fk.Columns {
			mask[column] = true
		}
	}
	// The RETURNING mask spans the [base | other] projection row (new at 0, old at ncols):
	// the NEW side joins minus the assigned columns (an assigned column's returned value is
	// the freshly computed one, not a storage read); the OLD side joins unconditionally
	// (old.col is always a storage read, assigned or not).
	if retNodes != nil {
		ncols := len(table.Columns)
		retMask := make([]bool, 2*ncols)
		for _, node := range retNodes {
			collectTouched(node, 0, retMask)
		}
		for i := range mask {
			if retMask[i] && !written[i] {
				mask[i] = true // new side
			}
			if retMask[ncols+i] {
				mask[i] = true // old side — always a storage read
			}
		}
	}
	// oldReturned marks the columns RETURNING reads from the old side, which the retained old row
	// keeps resolved.
	var oldReturned []bool
	if retNodes != nil {
		ncols := len(table.Columns)
		retMask := make([]bool, 2*ncols)
		for _, node := range retNodes {
			collectTouched(node, 0, retMask)
		}
		oldReturned = retMask[ncols:]
	}
	// Plan and execute the target scan through the shared mutation access-path seam. The keyed batch
	// is over the pre-update state and feeds the unchanged two-phase rewrite below.
	scanBefore := meter.Accrued
	var batch mutationScanBatch
	if upd.fkTarget != nil {
		batch, err = db.fkKeyedScan(upd.fkTarget, upd.Table, mask)
	} else {
		batch, err = db.executeMutationScan(db.planMutationScan(upd.DB, table, filter, contradiction), upd.Table, bound, env, meter, mask)
	}
	if err != nil {
		return outcome{}, err
	}
	scanActual := meter.Accrued - scanBefore
	if batch.empty {
		db.explainActual.mutationScan(upd.Table, filter, scanActual, scanActual, 0, 0)
		return dmlOutcome(retNames, retTypes, nil, 0, meter.Accrued), nil
	}
	entries, overlap, slabs := batch.entries, batch.pages, batch.slabs
	blockCost := costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(batch.fetches)
	meter.Charge(blockCost)
	scanActual += blockCost
	filterActual := scanActual
	assignedCol := make([]bool, len(store.colTypes))
	copy(assignedCol, written)
	// The SET expressions' host calls prefetch over the scanned rows, which are in hand
	// (extensibility.md §4.2.1 "in-hand mutation sites"): a chunk is gathered at the first row that
	// reaches the assignments, from the stored rows — a column the lazy load left unfetched is not
	// read, and its row is answered alone at replay.
	var setBatch *hostBatch
	var scanned []storedRow
	{
		sources := make([]*rExpr, len(plans))
		for i := range plans {
			sources[i] = plans[i].source
		}
		if setBatch = newHostBatch(sources, db.session.env.hosts); setBatch != nil {
			scanned = make([]storedRow, len(entries))
			for i := range entries {
				scanned[i] = entries[i].Row
			}
		}
	}
	for ei, e := range entries {
		if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned row (CLAUDE.md §13)
			return outcome{}, err
		}
		meter.Charge(costs.StorageRowRead)
		scanActual += costs.StorageRowRead
		filterActual += costs.StorageRowRead
		// Materialize the filter's + assignment sources' columns if the lazy load left them
		// unfetched — exactly the touched set the block above charged (large-values.md §14).
		row, err := store.resolveColumns(e.Row, mask)
		if err != nil {
			return outcome{}, err
		}
		if filter != nil {
			beforeFilter := meter.Accrued
			matched, err := filter.evalFilter(row, env, meter)
			if err != nil {
				return outcome{}, err
			}
			if !matched {
				filterActual += meter.Accrued - beforeFilter
				continue
			}
			filterActual += meter.Accrued - beforeFilter
		}
		// A generated action's keyed target: the row must reference a batch tuple, and an ON UPDATE
		// CASCADE substitutes that tuple's new values for its placeholder assignments (§6.6).
		var mapped []Value
		if upd.fkTarget != nil {
			i, ok, err := upd.fkTarget.match(row)
			if err != nil {
				return outcome{}, err
			}
			if !ok {
				continue
			}
			if upd.fkTarget.next != nil {
				mapped = upd.fkTarget.next[i]
			}
		}
		// The OLD row is retained for index-entry removal (its key/index columns are read directly
		// below); resolve its inline-deferred values (lazy-record.md §5b — a key column is always
		// inline, so cost-free) so that maintenance sees resident values.
		if row, err = store.resolveInlineColumns(row); err != nil {
			return outcome{}, err
		}
		newRow := make(storedRow, len(row))
		copy(newRow, row)
		nullCol := -1
		if setBatch != nil {
			setBatch.setRow(ei, scanned, len(scanned), env, meter)
			env.hostBatch = setBatch
		}
		for _, p := range plans {
			raw, err := p.source.eval(row, env, meter)
			if err != nil {
				return outcome{}, err
			}
			if mapped != nil {
				raw, err = fkCascadeValue(mapped[slices.Index(upd.fkTarget.fk.Columns, p.idx)], p.target)
				if err != nil {
					return outcome{}, err
				}
			}
			// NOT NULL over the complete new row, after every assignment (error-fields.md §9.5).
			if p.notNull && raw.kind == ValNull {
				if err := db.applyAssignDomain(p, NullValue(), env.rng, meter); err != nil {
					return outcome{}, err
				}
				if nullCol < 0 {
					nullCol = p.idx
				}
				newRow[p.idx] = NullValue()
				continue
			}
			checked, err := p.check(raw, db.meteredInputZone(meter))
			if err != nil {
				return outcome{}, stampTable(err, table.Name)
			}
			if err := db.applyAssignDomain(p, checked, env.rng, meter); err != nil {
				return outcome{}, err
			}
			newRow[p.idx] = checked
		}
		env.hostBatch = nil
		// Recompute the generated columns over the assigned row, before NOT NULL
		// (generated-columns.md §3.1 step 2); a NULL into NOT NULL joins the row-wide check.
		if generated != nil {
			var err error
			if nullCol, err = db.computeGenerated(table.Columns, store.colTypes, generated, newRow, env.rng, meter, table.Name, nullCol); err != nil {
				return outcome{}, err
			}
		}
		if nullCol >= 0 {
			return outcome{}, db.notNullRowViolation(table.Name, table.Columns[nullCol].Name, newRow)
		}
		// An unassigned non-key column carries its stored large value over deferred — taken from the
		// stored row, so the statement reading it does not matter — and the rewrite neither re-reads
		// nor recompresses it while the commit keeps its chain (large-values.md §15); every other
		// deferred value is resolved — unmetered, part of the rewrite like commit work (§14). CHECK and
		// RETURNING read a carried value through the evaluator's demand fault, also unmetered.
		for i := range newRow {
			carried := !assignedCol[i] && !slices.Contains(pkMembers, i)
			if sv := e.Row[i]; carried && sv.kind == valUnfetched && sv.unfetched().Form != 0x00 {
				newRow[i] = sv
			} else if newRow[i].kind == valUnfetched {
				if newRow[i], err = store.resolveValue(i, newRow[i].unfetched()); err != nil {
					return outcome{}, err
				}
			}
		}
		// CHECK constraints, in name order, on the post-assignment row — after the
		// assignments coerced (22003/23502 in p.check above), on the new row
		// (constraints.md §4.4). Every check evaluates (not only those mentioning assigned
		// columns); TRUE and NULL pass, the first FALSE aborts the statement (phase 1 —
		// nothing has been written).
		if err := evalChecks(checks, table.Name, newRow, env, meter); err != nil {
			return outcome{}, err
		}
		// The row's NEW storage key: recomputed from the post-assignment row when a key member
		// was assigned (re-keying), else the unchanged old key.
		newKey := e.Key
		if pkChanged {
			if newKey, err = encodePkKey(store.colTypes, pkMembers, colls, newRow); err != nil {
				return outcome{}, err
			}
		}
		// A carried value stays deferred only where the new row's plan stores it in its stored form;
		// the rest are resolved, so the stored row plans exactly as a resident one would
		// (large-values.md §15).
		if newRow, err = store.settleCarried(newKey, newRow); err != nil {
			return outcome{}, err
		}
		// The old row is kept only for maintenance; its large values return to their stored forms
		// unless RETURNING reads them from the old side.
		updates = append(updates, pending{key: e.Key, newKey: newKey, row: newRow, oldRow: retainedOldRow(row, e.Row, oldReturned)})
	}
	db.explainActual.mutationScan(upd.Table, filter, scanActual, filterActual, len(entries), len(updates))

	// PRIMARY KEY end-state validation for a re-keying UPDATE (the storage key changed): like
	// UNIQUE (indexes.md §8) this is an END-STATE check — the new keys must be distinct from each
	// other (in-batch) and from every NON-rewritten stored key (a rewritten row's old key is
	// vacated by this statement, so a row landing on it is fine). A collision traps 23505 on the
	// PK's derived <table>_pkey name, reported BEFORE the secondary UNIQUE probes (PG reports the
	// PK first). Unmetered, phase 1.
	if pkChanged {
		rewritten := make(map[string]struct{}, len(updates))
		for _, u := range updates {
			rewritten[string(u.key)] = struct{}{}
		}
		batch := make(map[string]struct{}, len(updates))
		for _, u := range updates {
			collides := false
			if _, dup := batch[string(u.newKey)]; dup {
				collides = true
			} else if _, exists, gerr := store.Get(u.newKey); gerr != nil {
				return outcome{}, gerr
			} else if _, own := rewritten[string(u.newKey)]; exists && !own {
				collides = true
			}
			if collides {
				return outcome{}, newUniqueViolation(table.Name, pkeyName(table.Name)).
					withDetail(db.pkDetail(table.Name, table.Columns, pkMembers, u.row, detailExists))
			}
			batch[string(u.newKey)] = struct{}{}
		}
	}

	// UNIQUE validation against the statement's END STATE (indexes.md §8 — a documented
	// PG divergence: PG checks per-row in heap order, so a transient collision like
	// `SET v = v + 1` fails there and succeeds here). Per unique index in catalog (name)
	// order, over the rewritten rows in scan (storage-key) order: the new prefixes must
	// not collide with each other (in-batch), nor with an existing entry whose suffix is
	// NOT a rewritten row's key (a rewritten row's old entry is being replaced, so it
	// cannot conflict). Unmetered validation, phase 1.
	if len(updates) > 0 {
		rewritten := make(map[string]struct{}, len(updates))
		for _, u := range updates {
			rewritten[string(u.key)] = struct{}{}
		}
		for ix := range table.Indexes {
			def := table.Indexes[ix]
			if !def.Unique {
				continue
			}
			rindex := &rindexes[ix]
			istore := db.relationSnap(upd.DB, table.Name).indexStore(def.Name)
			batch := make(map[string]struct{})
			for _, u := range updates {
				prefix, ok, err := db.indexPrefix(store.colTypes, colls, rindex, u.row)
				if err != nil {
					return outcome{}, err
				}
				if !ok {
					continue
				}
				conflict := false
				if _, dup := batch[string(prefix)]; dup {
					conflict = true
				} else {
					entries, err := istore.RangeEntries(uniqueProbeBound(prefix))
					if err != nil {
						return outcome{}, err
					}
					for _, e := range entries {
						if _, own := rewritten[string(e.Key[len(prefix):])]; !own {
							conflict = true
							break
						}
					}
				}
				if conflict {
					return outcome{}, newUniqueViolation(table.Name, def.Name).
						withDetail(db.indexDetail(table.Name, table.Columns, &def, rindex, u.row, detailExists))
				}
				batch[string(prefix)] = struct{}{}
			}
		}
	}

	// The check option (views.md §15.6): each new row, in scan order, after the end-state PK and
	// UNIQUE checks and before EXCLUDE and FOREIGN KEY.
	for _, u := range updates {
		if err := evalViewChecks(viewChecks, u.row, env, meter); err != nil {
			return outcome{}, err
		}
	}

	// EXCLUDE end-state validation (spec/design/gist.md §7), mirroring UNIQUE's: each updated NEW row
	// must conflict with no OTHER row in the statement's END STATE — neither a STORED row that is NOT
	// being updated (probe the backing GiST tree, drop a hit whose storage key is a rewritten OLD key
	// — that row is vacated) nor another updated NEW row (pairwise). The NULL rule / empty-range
	// exempt a row, as does a partial constraint's not-TRUE predicate (§7.1); a btree exclusion probes
	// its ordered index (§7.2). An end-state-valid swap thus succeeds where PG fails the per-row
	// transient (the documented UNIQUE end-state divergence). Unmetered, phase 1, before any write.
	if len(table.Exclusions) > 0 && len(updates) > 0 {
		rewritten := make(map[string]struct{}, len(updates))
		newRows := make([]storedRow, len(updates))
		for i, u := range updates {
			rewritten[string(u.key)] = struct{}{}
			newRows[i] = u.row
		}
		if err := db.validateExclusions(upd.DB, table, store.colTypes, newRows, rewritten); err != nil {
			return outcome{}, err
		}
	}

	// FOREIGN KEY child-side (constraints.md §6.4): re-validate an FK only when the statement
	// assigns one of its local columns (an unchanged value stays valid). Each updated NEW row must
	// reference an existing parent key — committed parent state, plus (for a self-reference) the
	// updated rows' new referenced values, so a row may reference a value another updated row now
	// supplies. Unmetered, phase 1, before any write.
	relation := table.Name
	assigned := make(map[int]struct{}, len(plans))
	for i, w := range written {
		if w {
			assigned[i] = struct{}{}
		}
	}
	fkTemp, hasFKs := db.fkDomain(upd.DB, upd.Table)
	for fki := range table.ForeignKeys {
		fk := &table.ForeignKeys[fki]
		touched := false
		for _, c := range fk.Columns {
			if _, ok := assigned[c]; ok {
				touched = true
				break
			}
		}
		if !touched {
			continue // this FK's local columns were not assigned
		}
		parent, ok := db.fkSnap(fkTemp).table(fk.RefTable)
		if !ok {
			continue
		}
		// The probe matches the parent's stored key, so a collated parent key column uses the
		// PARENT's collation (§2.12).
		parentColls := db.columnCollations(parent.Columns)
		batch := make(map[string]struct{})
		if fk.RefTable == relation {
			for _, u := range updates {
				probe, ok, err := buildFkProbe(fk, parent, parentColls, u.row, fk.RefColumns)
				if err != nil {
					return outcome{}, err
				}
				if ok {
					batch[string(probe.bytes)] = struct{}{}
				}
			}
		}
		for _, u := range updates {
			probe, ok, err := buildFkProbe(fk, parent, parentColls, u.row, fk.Columns)
			if err != nil {
				return outcome{}, err
			}
			if !ok {
				// A NULL local column → exempt (MATCH SIMPLE); MATCH FULL exempts only all-NULL.
				if fkMatchFullViolated(fk, u.row) {
					if err := db.fkChildCheck(relation, table.Columns, fk, fkProbe{}, false, u.row, fkTemp); err != nil {
						return outcome{}, err
					}
				}
				continue
			}
			if _, inBatch := batch[string(probe.bytes)]; inBatch {
				continue
			}
			if err := db.fkChildCheck(relation, table.Columns, fk, probe, true, u.row, fkTemp); err != nil {
				return outcome{}, err
			}
		}
	}

	// Parent-side validation and generated actions run after the target rows reach their new
	// statement state. `table` remains the catalog snapshot defining each old/new transition.

	// Each rewritten row's disposition plan may attempt compression (a record over RECORD_MAX)
	// — meter the attempts (value_compress, cost.md §3) and enforce the ceiling BEFORE phase 2
	// writes anything, preserving all-or-nothing.
	var cunits int64
	for _, u := range updates {
		cunits += int64(store.WriteCompressUnits(u.newKey, u.row))
	}
	meter.Charge(costs.RowWrite*int64(len(updates)) + costs.ValueCompress*cunits)
	if err := meter.Checkpoint(); err != nil {
		return outcome{}, err
	}

	// The RETURNING projection (grammar.md §32, cost.md §3): evaluate over the matched rows'
	// NEW (post-assignment, fully resident) values — all validation has passed, nothing is
	// written yet, so subqueries in the list read the pre-statement snapshot and a 54P01 here
	// writes nothing (all-or-nothing).
	var returned [][]Value
	if retNodes != nil {
		prows := make([]storedRow, len(updates))
		olds := make([]storedRow, len(updates))
		for i := range updates {
			prows[i] = updates[i].row
			olds[i] = updates[i].oldRow
		}
		if returned, err = db.projectReturning(retNodes, prows, olds, bound, ctx, meter); err != nil {
			return outcome{}, err
		}
	}

	// Index maintenance (indexes.md §4): an entry moves only when its key CHANGED — equal
	// old/new keys leave the index tree untouched (part of the contract: it keeps the
	// copy-on-write dirty set, and so the commit's written pages, byte-identical across
	// cores). An entry key is `indexed-cols || storage-key`, so a re-keyed row moves EVERY
	// one of its entries (the suffix changed); a non-PK UPDATE keeps the suffix and moves
	// only entries whose indexed columns changed.
	indexMoves := make([][]indexMove, len(table.Indexes))
	for _, u := range updates {
		for k := range table.Indexes {
			// The row's old and new entry SETS (one entry for an ordered index, one per term for
			// GIN — gin.md §5). Remove old−new, insert new−old: a shared entry is left untouched,
			// keeping the copy-on-write dirty set byte-identical across cores. Computed via a &db
			// pass (evaluating any expression key), before the phase-2 writes.
			oldEks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], u.key, u.oldRow)
			if err != nil {
				return outcome{}, err
			}
			newEks, err := db.indexEntries(table.Columns, store.colTypes, colls, &rindexes[k], u.newKey, u.row)
			if err != nil {
				return outcome{}, err
			}
			removals, insertions := indexChanges(oldEks, newEks)
			if len(removals) > 0 || len(insertions) > 0 {
				indexMoves[k] = append(indexMoves[k], indexMove{removals: removals, insertions: insertions, oldLen: len(u.key), newLen: len(u.newKey)})
			}
		}
	}

	// Phase 2: write the validated rows, then move the changed index entries.
	// Writes land in working (writeStore), even when the scan above read the pin. A non-PK
	// UPDATE replaces each row in place (the fast path). A re-keying UPDATE vacates every OLD key
	// first and then places each row at its NEW key — a two-pass so a chain or swap of keys among
	// the updated rows never transiently collides (the end state is collision-free, validated
	// above). The index entries move the same way (all removals across rows, then all insertions),
	// since a moved row's new entry can equal another moved row's not-yet-removed old entry.
	if pkChanged {
		for _, u := range updates {
			if _, err := writeStore.Remove(u.key); err != nil {
				return outcome{}, err
			}
		}
		for _, u := range updates {
			inserted, err := writeStore.Insert(u.newKey, u.row)
			if err != nil {
				return outcome{}, err
			}
			if !inserted {
				// Reachable only under the writable-CTE read pin (writable-cte.md §7): an earlier
				// sub-statement staged this key, unseen by phase 1. Aborts all-or-nothing, matching
				// INSERT. For a single statement, phase 1's end-state check caught every duplicate.
				return outcome{}, newUniqueViolation(table.Name, pkeyName(table.Name))
			}
		}
	} else {
		for _, u := range updates {
			if err := writeStore.Replace(u.key, u.row); err != nil {
				return outcome{}, err
			}
		}
	}
	for k, def := range table.Indexes {
		istore := db.writeIndexStoreScoped(upd.DB, table.Name, def.Name)
		moves := indexMoves[k]
		collision := func() error {
			if pkChanged {
				return newUniqueViolation(table.Name, def.Name)
			}
			return newError(DataCorrupted, "index entry keys are unique (storage-key suffix)")
		}
		if def.Kind == indexGin && ginBatchUpdate(moves) {
			ok, err := ginEditMoves(istore, moves, meter)
			if err != nil {
				return outcome{}, err
			}
			if !ok {
				return outcome{}, collision()
			}
			continue
		}
		remove := func(mv indexMove) error {
			for _, oldEk := range mv.removals {
				if _, err := indexEntryRemove(istore, def.Kind, oldEk, mv.oldLen, meter); err != nil {
					return err
				}
			}
			return nil
		}
		if pkChanged {
			for _, mv := range moves {
				if err := remove(mv); err != nil {
					return outcome{}, err
				}
			}
		}
		for _, mv := range moves {
			if !pkChanged {
				if err := remove(mv); err != nil {
					return outcome{}, err
				}
			}
			for _, newEk := range mv.insertions {
				inserted, err := indexEntryInsert(istore, def.Kind, newEk, mv.newLen, meter)
				if err != nil {
					return outcome{}, err
				}
				if !inserted {
					return outcome{}, collision()
				}
			}
		}
	}
	if err := db.syncPendingWrites(meter); err != nil {
		return outcome{}, err
	}
	if len(updates) > 0 {
		db.markEstimatorMutation(upd.DB, upd.Table)
	}
	fkUpdates := make([]fkUpdateTransition, len(updates))
	for i := range updates {
		fkUpdates[i] = fkUpdateTransition{newRow: updates[i].row, oldRow: updates[i].oldRow}
	}
	if err := db.applyFkUpdateActions(table, fkUpdates, meter, fkTemp, hasFKs); err != nil {
		return outcome{}, err
	}
	return dmlOutcome(retNames, retTypes, returned, int64(len(updates)), meter.Accrued), nil
}

// RowsInKeyOrder returns a table's rows in primary-key (encoded byte) order in the visible snapshot,
// or nil if the table does not exist. A test/debug convenience — the SELECT path scans through
// IterInKeyOrder directly (propagating fault errors); these callers are in-memory, where a scan never
// faults, so the error is inert and panicking on it surfaces a genuine bug rather than hiding it.
func (db *engine) rowsInKeyOrder(name string) []storedRow {
	snap := db.readSnap()
	if db.isTempTable(name) { // temp tables live in the session temp snapshot (temp-tables.md §2)
		snap = db.tempSnap()
	}
	store, ok := snap.stores[name]
	if !ok {
		return nil
	}
	rows, err := store.IterInKeyOrder()
	if err != nil {
		panic(err)
	}
	// Fully materialize every value — the helper's callers compare whole rows, so no
	// unfetched reference may escape (large-values.md §14).
	for i := range rows {
		if rows[i], err = store.resolveAll(rows[i]); err != nil {
			panic(err)
		}
	}
	return rows
}

// insertDefaultNeeds reports which columns an INSERT can apply a default to (spec/design/extensibility.md
// §7.1.1): every omitted column (provided[i] < 0 — including DEFAULT VALUES and OVERRIDING USER VALUE
// identity columns) and every column a VALUES row fills with a top-level DEFAULT. rows is nil for a
// SELECT source, whose projection never yields DEFAULT. A row of the wrong arity is skipped here; the
// caller reports it.
func insertDefaultNeeds(provided []int, rows [][]insertValue) []bool {
	need := make([]bool, len(provided))
	for i, p := range provided {
		if p < 0 {
			need[i] = true
			continue
		}
		for _, values := range rows {
			if p < len(values) && values[p].IsDefault {
				need[i] = true
				break
			}
		}
	}
	return need
}

// assignedMask marks the columns an assignment list writes (the SET targets).
func assignedMask(n int, plans []assignPlan) []bool {
	m := make([]bool, n)
	for _, p := range plans {
		m[p.idx] = true
	}
	return m
}
