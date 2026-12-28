package jed

// Cross-check: the hand-written type and error constants in the Go core must match
// the canonical spec data tables (CLAUDE.md §5). The spec TOML is parsed with a tiny
// purpose-built reader (no third-party dependency — the Go core is pure-Go and the
// spec tables are simple), so this stays a test-time-only concern. If the spec
// changes and the core doesn't (or vice versa), this fails.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func specPath(t *testing.T, rel string) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		p := filepath.Join(dir, "spec", rel)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate spec/%s from %s", rel, dir)
		}
		dir = parent
	}
}

// Every scalar's default B-tree operator class (btree_opclass, spec/design/upsert.md §2) matches
// scalarType.BtreeOpclass; a type without the field has no class.
func TestBtreeOpclassesMatchSpec(t *testing.T) {
	t.Parallel()
	for _, row := range readTomlTables(t, specPath(t, "types/scalars.toml"), "type") {
		id := row.str("id")
		want := ""
		if row.has("btree_opclass") {
			want = row.str("btree_opclass")
		}
		st, ok := scalarTypeFromName(id)
		if !ok {
			// A built-in with no scalar member (builtin-registration.md §3.6 item 5): its column's
			// class, which an inference decoration names.
			e := scalarlessBuiltinNamed(id)
			if e == nil {
				t.Fatalf("unknown type id %s", id)
			}
			if got := columnBtreeOpclass(hostT(e)); got != want || canonicalBtreeOpclass(want) != want {
				t.Errorf("%s btree_opclass: got %q (canonical %q), want %q", id, got, canonicalBtreeOpclass(want), want)
			}
			continue
		}
		if got := st.BtreeOpclass(); got != want {
			t.Errorf("%s btree_opclass: got %q, want %q", id, got, want)
		}
	}
}

func TestScalarTypesMatchSpec(t *testing.T) {
	t.Parallel()
	tables := readTomlTables(t, specPath(t, "types/scalars.toml"), "type")

	// The storable scalar types are exactly the three integers; each maps to a
	// ScalarType with matching width/range/rank/encoding (CLAUDE.md §5 cross-check).
	integers := 0
	var boolean *tomlRow
	for i := range tables {
		row := tables[i]
		if row.str("family") != "integer" {
			if row.str("id") == "boolean" {
				boolean = &tables[i]
			}
			continue
		}
		integers++
		id := row.str("id")
		st, ok := scalarTypeFromName(id)
		if !ok {
			t.Fatalf("unknown type id %q", id)
		}
		if st.CanonicalName() != id {
			t.Errorf("%s: canonical name mismatch", id)
		}
		if !row.boolVal("storable") {
			t.Errorf("%s: should be storable", id)
		}
		if got, want := int64(st.WidthBytes()*8), row.int("bits"); got != want {
			t.Errorf("%s: bits got %d want %d", id, got, want)
		}
		if got, want := st.Min(), row.int("min"); got != want {
			t.Errorf("%s: min got %d want %d", id, got, want)
		}
		if got, want := st.Max(), row.int("max"); got != want {
			t.Errorf("%s: max got %d want %d", id, got, want)
		}
		if got, want := int64(st.Rank()), row.int("rank"); got != want {
			t.Errorf("%s: rank got %d want %d", id, got, want)
		}
		for _, alias := range row.strs("aliases") {
			if a, ok := scalarTypeFromName(alias); !ok || a != st {
				t.Errorf("alias %q should resolve to %s", alias, id)
			}
		}
	}
	if integers != 3 {
		t.Fatalf("expected 3 storable integer scalar types, got %d", integers)
	}

	// boolean is a storable non-integer scalar (storable = true): it resolves to a column
	// ScalarType, canonical-names to "boolean", and its aliases resolve. It has no integer
	// fields (bits/min/max/rank), so those accessors are not exercised here.
	if boolean == nil {
		t.Fatal("boolean type missing from scalars.toml")
	}
	if boolean.str("family") != "boolean" {
		t.Errorf("boolean: family mismatch")
	}
	if !boolean.boolVal("storable") {
		t.Errorf("boolean must be storable this slice")
	}
	boolTy, ok := scalarTypeFromName("boolean")
	if !ok {
		t.Fatalf("boolean should resolve to a ScalarType")
	}
	if boolTy.CanonicalName() != "boolean" {
		t.Errorf("boolean: canonical name mismatch")
	}
	for _, alias := range boolean.strs("aliases") {
		if a, ok := scalarTypeFromName(alias); !ok || a != boolTy {
			t.Errorf("alias %q should resolve to boolean", alias)
		}
	}

	// decimal: storable, the decimal family; aliases resolve; the precision/scale caps match
	// the decimal module's constants (a cross-core contract, spec/design/decimal.md §2).
	var decimal *tomlRow
	var text *tomlRow
	for i := range tables {
		switch tables[i].str("id") {
		case "decimal":
			decimal = &tables[i]
		case "text":
			text = &tables[i]
		}
	}
	if text == nil || !text.boolVal("storable") || mustType(t, "text") != scalarText {
		t.Error("text type missing or not storable")
	}
	if decimal == nil {
		t.Fatal("decimal type missing from scalars.toml")
	}
	if decimal.str("family") != "decimal" {
		t.Errorf("decimal: family mismatch")
	}
	if !decimal.boolVal("storable") {
		t.Errorf("decimal must be storable")
	}
	if scalarDecimal.CanonicalName() != "decimal" {
		t.Errorf("decimal canonical name mismatch")
	}
	for _, name := range []string{"decimal", "numeric", "dec"} {
		if got, ok := scalarTypeFromName(name); !ok || got != scalarDecimal {
			t.Errorf("%q should resolve to decimal", name)
		}
	}
	if got, want := decimal.int("max_precision"), int64(maxPrecision); got != want {
		t.Errorf("max_precision: spec %d, module %d", got, want)
	}
	if got, want := decimal.int("max_scale"), int64(maxScale); got != want {
		t.Errorf("max_scale: spec %d, module %d", got, want)
	}
	if got, want := decimal.int("max_int_digits"), int64(decimalMaxIntDigits); got != want {
		t.Errorf("max_int_digits: spec %d, module %d", got, want)
	}

	// uuid: storable, the uuid family, fixed-width (the first non-integer with a width_bytes).
	// Its on-disk width (16) is a cross-core contract, so cross-check it against the spec.
	var uuid *tomlRow
	for i := range tables {
		if tables[i].str("id") == "uuid" {
			uuid = &tables[i]
		}
	}
	if uuid == nil {
		t.Fatal("uuid type missing from scalars.toml")
	}
	if uuid.str("family") != "uuid" {
		t.Errorf("uuid: family mismatch")
	}
	if !uuid.boolVal("storable") {
		t.Errorf("uuid must be storable")
	}
	// uuid has no scalar member (builtin-registration.md §3.6 item 5): the name resolves to its entry,
	// which stores in bytes(16) through the class carrier.
	if _, ok := scalarTypeFromName("uuid"); ok {
		t.Errorf("\"uuid\" should name no scalar member")
	}
	if bt, ok := builtinTypeNamed("uuid"); !ok || bt.hostEntry() != uuidHostType || bt.CanonicalName() != "uuid" {
		t.Errorf("\"uuid\" should resolve to the preloaded uuid entry")
	}
	if ct := hostColType(uuidHostType); ct.Scalar != carrierBytes || ct.hostWidth != 16 || ct.Scalar.WidthBytes() != 16 {
		t.Errorf("uuid should store as bytes(16), got %v/%d", ct.Scalar, ct.hostWidth)
	}
}

func mustType(t *testing.T, name string) scalarType {
	t.Helper()
	ty, ok := scalarTypeFromName(name)
	if !ok {
		t.Fatalf("type %q should resolve", name)
	}
	return ty
}

func TestErrorCodesAreRegistered(t *testing.T) {
	t.Parallel()
	// The generated SQLState table (codegen middle path, CLAUDE.md §5) must match the canonical
	// registry. The drift gate (`mise run verify`) pins the generated file; this test additionally
	// compiles the generated Errors slice in and asserts it matches registry.toml row-for-row
	// (the enum is not iterable, so the cross-check walks Errors).
	rows := readTomlTables(t, specPath(t, "errors/registry.toml"), "error")
	if len(rows) != len(errorDescs) {
		t.Fatalf("error count: registry %d, generated %d", len(rows), len(errorDescs))
	}
	for i, row := range rows {
		d := errorDescs[i]
		if d.Code != row.str("code") {
			t.Errorf("row %d code: got %q, want %q", i, d.Code, row.str("code"))
		}
		if d.Name != row.str("name") {
			t.Errorf("%s name: got %q, want %q", d.Code, d.Name, row.str("name"))
		}
		if d.Class != row.str("class") {
			t.Errorf("%s class: got %q, want %q", d.Code, d.Class, row.str("class"))
		}
	}
	// Spot-check that the enum's Code() agrees with the data.
	if NumericValueOutOfRange.Code() != "22003" {
		t.Errorf("NumericValueOutOfRange code mismatch")
	}
	if DivisionByZero.Code() != "22012" {
		t.Errorf("DivisionByZero code mismatch")
	}
}

func TestOperatorsMatchSpec(t *testing.T) {
	t.Parallel()
	// The generated operator descriptor table (codegen middle path, CLAUDE.md §5) must
	// match the canonical catalog field-for-field.
	// A row another core has and Go does not yet is not Go's (catalog.toml cores).
	var rows []tomlRow
	for _, row := range readTomlTables(t, specPath(t, "functions/catalog.toml"), "operator") {
		if cores := row.strs("cores"); len(cores) == 0 || slices.Contains(cores, "go") {
			rows = append(rows, row)
		}
	}
	if len(rows) != len(builtinTier().operators) {
		t.Fatalf("operator count: spec %d, generated %d", len(rows), len(builtinTier().operators))
	}
	// Operators are overloaded across operand families (one row per (name, arg_families)
	// — e.g. `eq` for integer and for text), so match on the full signature, not the name: the
	// kind (a function row may share an operator row's internal name, div) and a row's exact
	// argument types (arg_types) too.
	find := func(name, kind string, fams, types []string) (operatorDesc, bool) {
		for _, d := range builtinTier().operators {
			if d.Name == name && (d.Kind == "function") == (kind == "function") &&
				strings.Join(d.ArgFamilies, ",") == strings.Join(fams, ",") &&
				strings.Join(d.ArgTypes, ",") == strings.Join(types, ",") {
				return *d, true
			}
		}
		return operatorDesc{}, false
	}
	for _, row := range rows {
		name := row.str("name")
		desc, ok := find(name, row.str("kind"), row.strs("arg_families"), row.strs("arg_types"))
		if !ok {
			t.Fatalf("generated table missing operator %q %v", name, row.strs("arg_families"))
		}
		if desc.Kind != row.str("kind") {
			t.Errorf("%s: kind got %q want %q", name, desc.Kind, row.str("kind"))
		}
		if int64(desc.Arity) != row.int("arity") {
			t.Errorf("%s: arity mismatch", name)
		}
		if desc.ArgResolution != row.str("arg_resolution") {
			t.Errorf("%s: arg_resolution mismatch", name)
		}
		if desc.Result != row.str("result") {
			t.Errorf("%s: result mismatch", name)
		}
		if desc.Null != row.str("null") {
			t.Errorf("%s: null mismatch", name)
		}
		wantPrec := int64(0)
		if row.has("precedence") {
			wantPrec = row.int("precedence")
		}
		if int64(desc.Precedence) != wantPrec {
			t.Errorf("%s: precedence got %d want %d", name, desc.Precedence, wantPrec)
		}
		if strings.Join(desc.ArgFamilies, ",") != strings.Join(row.strs("arg_families"), ",") {
			t.Errorf("%s: arg_families mismatch", name)
		}
		if strings.Join(desc.Errors, ",") != strings.Join(row.strs("errors"), ",") {
			t.Errorf("%s: errors mismatch", name)
		}
		// Optional named/default-argument metadata (functions.md §11); absent ⇒ empty slice.
		if strings.Join(desc.ArgNames, ",") != strings.Join(row.strs("arg_names"), ",") {
			t.Errorf("%s: arg_names mismatch", name)
		}
		if strings.Join(desc.ArgDefaults, ",") != strings.Join(row.strs("arg_defaults"), ",") {
			t.Errorf("%s: arg_defaults mismatch", name)
		}
		if row.has("symbol") {
			if desc.Symbol != row.str("symbol") {
				t.Errorf("%s: symbol got %q want %q", name, desc.Symbol, row.str("symbol"))
			}
		} else if desc.Symbol != "" {
			t.Errorf("%s: expected empty symbol, got %q", name, desc.Symbol)
		}
	}
}

func TestAggregatesMatchSpec(t *testing.T) {
	t.Parallel()
	// The generated aggregate descriptor table must match the canonical catalog's
	// [[aggregate]] rows field-for-field (codegen middle path, CLAUDE.md §5). Aggregates are
	// overloaded across operand families (one row per (name, arg_families)), like operators.
	rows := readTomlTables(t, specPath(t, "functions/catalog.toml"), "aggregate")
	if len(rows) != len(builtinTier().aggregates) {
		t.Fatalf("aggregate count: spec %d, generated %d", len(rows), len(builtinTier().aggregates))
	}
	find := func(name string, fams []string) (aggregateDesc, bool) {
		for _, d := range builtinTier().aggregates {
			if d.Name == name && strings.Join(d.ArgFamilies, ",") == strings.Join(fams, ",") {
				return *d, true
			}
		}
		return aggregateDesc{}, false
	}
	for _, row := range rows {
		name := row.str("name")
		desc, ok := find(name, row.strs("arg_families"))
		if !ok {
			t.Fatalf("generated table missing aggregate %q %v", name, row.strs("arg_families"))
		}
		if row.str("kind") != "aggregate" {
			t.Errorf("%s: kind got %q want aggregate", name, row.str("kind"))
		}
		if desc.Surface != row.str("surface") {
			t.Errorf("%s: surface mismatch", name)
		}
		if desc.Arg != row.str("arg") {
			t.Errorf("%s: arg mismatch", name)
		}
		if desc.Result != row.str("result") {
			t.Errorf("%s: result mismatch", name)
		}
		if desc.Null != row.str("null") {
			t.Errorf("%s: null mismatch", name)
		}
		if strings.Join(desc.Errors, ",") != strings.Join(row.strs("errors"), ",") {
			t.Errorf("%s: errors mismatch", name)
		}
	}
}

func TestSetReturningMatchSpec(t *testing.T) {
	t.Parallel()
	// The generated set-returning descriptor table must match the canonical catalog's
	// [[set_returning]] rows field-for-field (codegen middle path, CLAUDE.md §5). SRFs are
	// overloaded across ARITY and argument family (one row per (name, arity, arg_families)) — functions.md §10.
	// A row another core has and Go does not is not Go's (catalog.toml cores).
	var rows []tomlRow
	for _, row := range readTomlTables(t, specPath(t, "functions/catalog.toml"), "set_returning") {
		if cores := row.strs("cores"); len(cores) == 0 || slices.Contains(cores, "go") {
			rows = append(rows, row)
		}
	}
	if len(rows) != len(builtinTier().setReturning) {
		t.Fatalf("set_returning count: spec %d, generated %d", len(rows), len(builtinTier().setReturning))
	}
	// Overloaded across arity and argument family (the integer and numeric generate_series).
	find := func(name string, arity int64, fams []string) (setReturningDesc, bool) {
		for _, d := range builtinTier().setReturning {
			if d.Name == name && int64(d.Arity) == arity && strings.Join(d.ArgFamilies, ",") == strings.Join(fams, ",") {
				return *d, true
			}
		}
		return setReturningDesc{}, false
	}
	for _, row := range rows {
		name := row.str("name")
		arity := row.int("arity")
		desc, ok := find(name, arity, row.strs("arg_families"))
		if !ok {
			t.Fatalf("generated table missing set_returning %q/arity-%d", name, arity)
		}
		if row.str("kind") != "set_returning" {
			t.Errorf("%s: kind got %q want set_returning", name, row.str("kind"))
		}
		if desc.Surface != row.str("surface") {
			t.Errorf("%s: surface mismatch", name)
		}
		if strings.Join(desc.ArgFamilies, ",") != strings.Join(row.strs("arg_families"), ",") {
			t.Errorf("%s: arg_families mismatch", name)
		}
		if desc.ArgResolution != row.str("arg_resolution") {
			t.Errorf("%s: arg_resolution mismatch", name)
		}
		if desc.Result != row.str("result") {
			t.Errorf("%s: result mismatch", name)
		}
		if desc.Column != row.str("column") {
			t.Errorf("%s: column mismatch", name)
		}
		if desc.ColumnSource != row.str("column_source") {
			t.Errorf("%s: column_source mismatch", name)
		}
		if desc.Null != row.str("null") {
			t.Errorf("%s: null mismatch", name)
		}
		if strings.Join(desc.Errors, ",") != strings.Join(row.strs("errors"), ",") {
			t.Errorf("%s: errors mismatch", name)
		}
	}
}

func TestCostScheduleMatchesSpec(t *testing.T) {
	t.Parallel()
	// The generated cost schedule (codegen middle path, CLAUDE.md §5/§13) must match the
	// canonical schedule.toml weight-for-weight. Cost is a cross-core contract (§8):
	// every core reads these weights.
	rows := readTomlTables(t, specPath(t, "cost/schedule.toml"), "unit")
	// The weight() switch below forces this cross-check to be updated whenever a unit is added
	// (a new unit with no Costs field fails), so we don't pin an exact count here.
	weight := func(id string) int64 {
		switch id {
		case "storage_row_read":
			return costs.StorageRowRead
		case "statistics_value":
			return costs.StatisticsValue
		case "page_read":
			return costs.PageRead
		case "constraint_check":
			return costs.ConstraintCheck
		case "value_compress":
			return costs.ValueCompress
		case "value_decompress":
			return costs.ValueDecompress
		case "scalar_byte":
			return costs.ScalarByte
		case "decimal_transcend":
			return costs.DecimalTranscend
		case "jsonpath_compile":
			return costs.JsonpathCompile
		case "jsonpath_step":
			return costs.JsonpathStep
		case "decimal_work":
			return costs.DecimalWork
		case "row_produced":
			return costs.RowProduced
		case "operator_eval":
			return costs.OperatorEval
		case "hash_build":
			return costs.HashBuild
		case "hash_probe":
			return costs.HashProbe
		case "aggregate_accumulate":
			return costs.AggregateAccumulate
		case "cte_scan_row":
			return costs.CteScanRow
		case "generated_row":
			return costs.GeneratedRow
		case "sequence_advance":
			return costs.SequenceAdvance
		case "gin_entry":
			return costs.GinEntry
		case "gist_descent":
			return costs.GistDescent
		case "collate":
			return costs.Collate
		case "timezone":
			return costs.Timezone
		case "regex_compile":
			return costs.RegexCompile
		case "regex_step":
			return costs.RegexStep
		case "window_result":
			return costs.WindowResult
		case "window_frame_step":
			return costs.WindowFrameStep
		case "varlen_compare":
			return costs.VarlenCompare
		case "sort_key":
			return costs.SortKey
		case "hash_key":
			return costs.HashKey
		case "row_write":
			return costs.RowWrite
		case "value_block":
			return costs.ValueBlock
		case "order_work":
			return costs.OrderWork
		case "nested_pair":
			return costs.NestedPair
		case "state_entry":
			return costs.StateEntry
		case "index_cover":
			return costs.IndexCover
		case "index_fetch":
			return costs.IndexFetch
		default:
			t.Fatalf("cost unit %q has no Costs field — update this cross-check", id)
			return 0
		}
	}
	for _, row := range rows {
		id := row.str("id")
		if got, want := weight(id), row.int("weight"); got != want {
			t.Errorf("%s: weight got %d want %d", id, got, want)
		}
	}
}

// TestRegistryCoversCatalog guards the function registry (extensibility.md §5): resolution is
// data-driven over the generated catalog tables, but a scalar function row's engine kernel binding
// and the result-code / plan interpreters stay hand-written per core. A catalog row added without a
// kernel at every type tuple, or with a result code no interpreter handles, fails here — not
// silently at some query's resolve.
func TestRegistryCoversCatalog(t *testing.T) {
	t.Parallel()
	probe := func(fam string) resolvedType {
		switch fam {
		case "decimal":
			return resolvedType{kind: rtDecimal}
		case "float":
			return resolvedType{kind: rtFloat64}
		case "uuid":
			return uuidRT
		case "interval":
			return intervalRT
		case "date":
			return dateRT
		case "timestamp":
			return timestampRT
		case "timestamptz":
			return timestamptzRT
		case "time":
			return timeRT
		case "text":
			return resolvedType{kind: rtText}
		case "bpchar":
			return resolvedType{kind: rtBpchar}
		case "bytea":
			return byteaRT
		case "boolean":
			return resolvedType{kind: rtBool}
		case "numeric":
			return resolvedType{kind: rtFloat64}
		case "json":
			return jsonRT
		case "jsonb":
			return jsonbRT
		default: // "integer" or "any"
			return resolvedType{kind: rtInt, intTy: scalarInt32}
		}
	}
	for i := range builtinTier().operators {
		o := builtinTier().operators[i]
		if o.Kind != "function" {
			continue
		}
		if _, ok := jsonImageClassify(o.Name); ok {
			// A JSON-image function (json-sql-functions.md §2.2): no kernel id — the kernel is the
			// reJsonImage eval, reached from resolveJSONImage. Its result is json/jsonb.
			if o.Result != "json" && o.Result != "jsonb" {
				t.Fatalf("JSON-image function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		}
		if o.Name == "string_to_array" {
			// The non-polymorphic array builder (array-functions.md §15), resolver-routed to its
			// array kernel; its result is the concrete text[].
			_ = arrayFuncID(o.Name)
			if o.Result != "text[]" {
				t.Errorf("string_to_array result code %q", o.Result)
			}
			continue
		}
		if builtinTier().isArrayFunc(o.Name) {
			// A polymorphic array function (array-functions.md §2): its kernel id comes from
			// arrayFuncID and its result is a reserved poly code or a scalar id.
			_ = arrayFuncID(o.Name) // panics if the name has no kernel id
			// A concrete array result `<scalar>[]` (array_positions → "i32[]") is also valid.
			concreteArray := false
			if base, ok := strings.CutSuffix(o.Result, "[]"); ok {
				_, concreteArray = scalarTypeFromName(base)
			}
			if _, ok := scalarTypeFromName(o.Result); o.Result != "anyarray" && o.Result != "anycompatiblearray" && o.Result != "anyelement" && !concreteArray && !ok {
				t.Fatalf("array function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		}
		if builtinTier().isVariadicFunc(o.Name) {
			// A VARIADIC function (array-functions.md §12 / json-sql-functions.md §2): the json/jsonb
			// builders route to jsonBuildClassify + an reJsonBuild node (json/jsonb result); the count
			// functions (num_nulls/num_nonnulls) keep variadicFuncID + reVariadic (a concrete scalar id).
			if _, _, isBuild := jsonBuildClassify(o.Name); isBuild {
				if _, ok := builtinSigNamed(o.Result); !ok {
					t.Fatalf("json builder %s has unhandled result code %s", o.Name, o.Result)
				}
				continue
			}
			_ = variadicFuncID(o.Name) // panics if the name has no kernel id
			if _, ok := scalarTypeFromName(o.Result); !ok {
				t.Fatalf("variadic function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		}
		if builtinTier().isRangeFunc(o.Name) {
			// range_merge is the SET range function (range-functions.md §4): result `anyrange`, its
			// kernel binding a reRangeSetOp node, evaluated by evalRangeSetOp, so it skips the accessor
			// result check.
			if o.Name == "range_merge" {
				if o.Result != "anyrange" {
					t.Fatalf("range_merge result code %s", o.Result)
				}
				continue
			}
			// A polymorphic range accessor (range-functions.md §1): its kernel is range_<name>
			// (kernels.toml; verify.rb check 27) and its result is a reserved poly code (anyelement) or
			// a scalar id (boolean).
			if _, ok := scalarTypeFromName(o.Result); o.Result != "anyelement" && !ok {
				t.Fatalf("range function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		}
		if isRangeCtorName(o.Name) {
			// A range constructor (range-functions.md §2): no scalar kernel id — the kernel is
			// evalRangeCtor, reached from the resolver. Its result is a concrete range id.
			if _, ok := rangeByName(o.Result); !ok {
				t.Fatalf("range constructor %s has non-range result code %s", o.Name, o.Result)
			}
			continue
		}
		switch o.Name {
		case "enum_first", "enum_last", "enum_range":
			// An enum support function (enum.md §6): its kernels (enum_first_label, …) bind the
			// reEnumFunc node at the bound enum.
			if o.Result != "anyenum" && o.Result != "anyarray" {
				t.Fatalf("enum function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		case "regexp_replace", "regexp_match", "regexp_like", "regexp_count", "regexp_substr", "regexp_instr",
			"regexp_split_to_array":
			// A regex scalar function (regex.md §8 / §8b): no scalar kernel id — the kernel is the
			// reRegexFunc eval, reached from the regexp kernels' binders. Its result is a scalar (text / boolean /
			// i32) or a concrete text[] code.
			concreteArray := false
			if base, ok := strings.CutSuffix(o.Result, "[]"); ok {
				_, concreteArray = scalarTypeFromName(base)
			}
			if _, ok := scalarTypeFromName(o.Result); !ok && !concreteArray {
				t.Fatalf("regex function %s has unhandled result code %s", o.Name, o.Result)
			}
			continue
		}
		tys := make([]resolvedType, len(o.ArgFamilies))
		for j, fam := range o.ArgFamilies {
			tys[j] = probe(fam)
		}
		// Every tuple of the row's member types binds an engine kernel (kernels.toml builtin), unless
		// a resolver hook types the row's name.
		tuples := [][]resolvedType{{}}
		if builtinTier().scalarHook(o.Name) != hookNone {
			tuples = nil
		}
		for _, fam := range o.ArgFamilies {
			var next [][]resolvedType
			for _, tu := range tuples {
				for _, st := range slotMembers(fam) {
					next = append(next, append(slices.Clone(tu), st.resolved()))
				}
			}
			tuples = next
		}
		for _, tu := range tuples {
			rk := o.kernelAt(tu)
			if rk == nil || rk.bind == nil {
				t.Fatalf("function %s %v has no engine kernel at %v", o.Name, o.ArgFamilies, tu)
			}
		}
		// The result code is "promoted" or a literal scalar-type id.
		if _, ok := builtinTypeNamed(o.Result); o.Result != "promoted" && !ok {
			t.Fatalf("function %s has unhandled result code %s", o.Name, o.Result)
		}
	}
	for i := range builtinTier().aggregates {
		a := builtinTier().aggregates[i]
		switch a.Result {
		case "i64", "decimal", "sum_widen", "same_as_input", "json", "jsonb", "boolean", "array_of_input", "text", "bytea", "f64":
		default:
			t.Fatalf("aggregate %s has unhandled result code %s", a.Name, a.Result)
		}
		// Every row registers as a reserved aggregate (registerReservedAggregates) of its arity.
		surface := toLowerASCII(a.Surface)
		if len(builtinTier().aggregateEntries(surface, len(a.ArgFamilies))) == 0 {
			t.Fatalf("aggregate %s(%v) has no reserved registration", a.Surface, a.ArgFamilies)
		}
	}
}

// TestIsFixedWidthPartitionsWidthBytes pins IsFixedWidth to the WidthBytes domain. The index
// tail-slot skip (executor.go indexBoundRows) advances over each trailing key component by
// WidthBytes, which returns 0 for the variable-width scalars (mis-parsing the row key).
// detectScanBound must therefore exclude a variable-width tail column from the index-bound
// pushdown — it gates on IsFixedWidth. So IsFixedWidth MUST be true exactly when WidthBytes is
// nonzero; this pins the two partitions together so a newly-added type cannot drift them apart
// (the latent gap this guards against — a mis-parsed key on a multi-column index with a
// text/decimal/bytea trailing key column under an equality on the leading column). interval's
// 16-byte span key is constant-width (layout-classes.md §3), so it skips like the others.
func TestIsFixedWidthPartitionsWidthBytes(t *testing.T) {
	t.Parallel()
	for _, st := range allScalarTypes() {
		if got, want := st.IsFixedWidth(), st.WidthBytes() != 0; got != want {
			t.Errorf("%v: IsFixedWidth=%v but WidthBytes=%d", st, got, st.WidthBytes())
		}
	}
	// The concrete partition, spelled out so the intent is legible and all 14 types are accounted
	// for (3 variable-width + 11 fixed-width).
	for _, st := range []scalarType{scalarText, scalarDecimal, carrierVarbytes} {
		if st.IsFixedWidth() {
			t.Errorf("%v should be variable-width", st)
		}
	}
	for _, st := range []scalarType{scalarInt16, scalarInt32, scalarInt64, scalarBool, carrierBytes, scalarFloat32, scalarFloat64, carrierInterval} {
		if !st.IsFixedWidth() {
			t.Errorf("%v should be fixed-width", st)
		}
	}
}

// TestLayoutClassesMatchSpec checks every built-in scalar's layout row against scalars.toml
// (spec/design/layout-classes.md §3): each type has exactly one row, its class and rules are the
// spec's, and a type's encoding.width_bytes is its class's constant body and key width — the widths
// the value codec, the leaf slot and the key slot read from the class.
func TestLayoutClassesMatchSpec(t *testing.T) {
	t.Parallel()
	seen := map[scalarType]bool{}
	for _, row := range readTomlTables(t, specPath(t, "types/scalars.toml"), "type") {
		id := row.str("id")
		st, ok := scalarTypeFromName(id)
		if !ok {
			// A built-in with no scalar member (builtin-registration.md §3.6 item 5): its entry
			// records its class.
			e := scalarlessBuiltinNamed(id)
			if e == nil {
				t.Fatalf("unknown type id %s", id)
			}
			class := layoutClasses[e.class()].name
			if e.class() == layoutBytes {
				class = fmt.Sprintf("%s(%d)", class, e.width)
			}
			if got, want := class, row.str("class"); got != want {
				t.Errorf("%s class: got %s, want %s", id, got, want)
			}
			continue
		}
		seen[st] = true
		lr, ok := st.layout()
		if !ok || lr.id != id {
			t.Fatalf("%s: no layout row", id)
		}
		class := layoutClasses[lr.class].name
		if lr.param != 0 {
			class = fmt.Sprintf("%s(%d)", class, lr.param)
		}
		if got, want := class, row.str("class"); got != want {
			t.Errorf("%s class: got %s, want %s", id, got, want)
		}
		rule := func(key string) uint8 {
			if !row.has(key) {
				return ruleClass
			}
			switch row.str(key) {
			case "custom":
				return ruleCustom
			case "none":
				return ruleNone
			}
			t.Fatalf("%s %s: unknown rule %q", id, key, row.str(key))
			return 0
		}
		if lr.equality != rule("equality") || lr.order != rule("order") || lr.key != rule("key") {
			t.Errorf("%s: rules %d/%d/%d disagree with scalars.toml", id, lr.equality, lr.order, lr.key)
		}
		if row.has("encoding.width_bytes") {
			w := int(row.int("encoding.width_bytes"))
			if st.classBodyWidth() != w || st.classKeyWidth() != w {
				t.Errorf("%s: class widths %d/%d, width_bytes %d", id, st.classBodyWidth(), st.classKeyWidth(), w)
			}
		} else if st.classBodyWidth() != 0 && !st.isClass(layoutInterval) {
			// interval's body is 16 bytes but scalars.toml gives it no width_bytes (its body is
			// multi-field; encoding.md §2.10).
			t.Errorf("%s: class body width %d but no width_bytes", id, st.classBodyWidth())
		}
	}
	for _, st := range allScalarTypes() {
		if !seen[st] {
			t.Errorf("%s: in the core but not scalars.toml", st.CanonicalName())
		}
	}
}

// TestLayoutVariableIsComplementOfFixed pins isSpillable as the exact complement of fixedValueWidth
// for every scalar column (format.go): a bytes(n) class (uuid) is fixed, never spillable.
func TestLayoutVariableIsComplementOfFixed(t *testing.T) {
	t.Parallel()
	for _, st := range allScalarTypes() {
		ct := colType{Scalar: st}
		_, fixed := fixedValueWidth(ct)
		if fixed == isSpillable(ct) {
			t.Errorf("%s: fixed=%v spillable=%v", st.CanonicalName(), fixed, isSpillable(ct))
		}
	}
}
