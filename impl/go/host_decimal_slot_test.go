package jed

// The fixed-width slot of a decimal-class host column naming decimal_io (format v89,
// spec/design/builtin-registration.md §7 step 7f; host-types.md §8): the parts the corpus cannot
// reach (CLAUDE.md §7) — the stored class a typmod selects, against numeric(p,s)'s, the type
// directory's flags bit 7 and its XX001s, and the reopen verdicts. The SQL behavior is
// types/host_class_lanes_jed.test; the bytes are the host_class_lanes_table.jed golden.

import (
	"context"
	"strings"
	"testing"
)

// ownDecApply is a decimal-class type's own typmod_apply: decimal_io's packing, applied as numeric's.
func ownDecApply(d Decimal, tm int32, explicit bool) (Decimal, error) {
	v, err := decimalHostTypmodApply(DecimalValue(d), tm, explicit)
	if err != nil {
		return Decimal{}, err
	}
	return *v.decimal(), nil
}

// decSlotEnv registers money2 (decimal_io) and money3, a decimal-class type with its own typmod.
func decSlotEnv(t *testing.T, money2Version uint32, money2Own bool) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	m2 := NewHostCodecType("money2", "test/dec", "decimal_io").WithVersion(money2Version)
	if money2Own {
		m2 = NewHostDecimalType("money2", "test/dec", func(s string) (Decimal, error) { return ParseDecimal(s) },
			func(d Decimal) string { return d.String() }).WithVersion(money2Version).
			WithDecimalTypmod(decimalHostTypmodIn, decimalHostTypmodOut, ownDecApply)
	}
	m3 := NewHostDecimalType("money3", "test/dec", func(s string) (Decimal, error) { return ParseDecimal(s) },
		func(d Decimal) string { return d.String() }).WithDecimalTypmod(decimalHostTypmodIn, decimalHostTypmodOut, ownDecApply)
	for _, ht := range []*HostType{m2, m3} {
		if err := b.RegisterType(ht); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

// A money2(p,s) table column stores exactly as numeric(p,s) does; a field, an element, a type with a
// typmod of its own and an unmodified use keep the variable-width codec.
func TestHostDecimalSlotColumnClass(t *testing.T) {
	env := decSlotEnv(t, 1, false)
	db := mustSession(memDBIn(env), SessionOptions{})
	mustExec(t, db, "CREATE DOMAIN dm AS money2(8,2)")
	mustExec(t, db, "CREATE DOMAIN dn AS numeric(8,2)")
	mustExec(t, db, "CREATE TYPE cm AS (a money2(8,2))")
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, "+
		"a money2(4,2), an numeric(4,2), b money2(9,3), bn numeric(9,3), c money2(18,0), cn numeric(18,0), "+
		"d money2(38,-5), dn numeric(38,-5), e money2(3,-2), en numeric(3,-2), f money2(39,2), fn numeric(39,2), "+
		"g money2, gn numeric, h dm, hn dn, i money2(8,2)[], j cm, k money3(8,2))")
	snap := db.engine.readSnap()
	tbl := snap.tables["t"]
	types := make(map[string]colType)
	for i := range tbl.Columns {
		types[tbl.Columns[i].Name] = storeColType(&tbl.Columns[i], snap.types, snap.enums)
	}
	for _, pair := range [][2]string{{"a", "an"}, {"b", "bn"}, {"c", "cn"}, {"d", "dn"}, {"e", "en"}, {"f", "fn"}, {"g", "gn"}, {"h", "hn"}} {
		h, n := types[pair[0]], types[pair[1]]
		if h.DecSlot != n.DecSlot || h.DecScale != n.DecScale {
			t.Fatalf("%s: slot %d scale %d, numeric's %d %d", pair[0], h.DecSlot, h.DecScale, n.DecSlot, n.DecScale)
		}
		hw, hf := fixedValueWidth(h)
		nw, nf := fixedValueWidth(n)
		if hw != nw || hf != nf || hf == isSpillable(h) || forEligible(h) != forEligible(n) {
			t.Fatalf("%s: leaf class differs from numeric's", pair[0])
		}
		if h.Host == nil {
			t.Fatalf("%s: the stored type lost its host type", pair[0])
		}
	}
	// A column of a domain over money2(8,2) takes the slot, as one over numeric(8,2) does.
	if types["a"].DecSlot != 2 || types["b"].DecSlot != 4 || types["c"].DecSlot != 8 || types["d"].DecSlot != 16 || types["f"].DecSlot != 0 || types["h"].DecSlot != 4 {
		t.Fatalf("slot widths: %d %d %d %d %d %d", types["a"].DecSlot, types["b"].DecSlot, types["c"].DecSlot, types["d"].DecSlot, types["f"].DecSlot, types["h"].DecSlot)
	}
	if types["i"].Elem == nil || types["i"].Elem.DecSlot != 0 || types["j"].Fields[0].Type.DecSlot != 0 || types["k"].DecSlot != 0 {
		t.Fatal("an element, a field or a type with its own typmod took a slot")
	}
	// A slot body decodes to a host value of the column's type.
	ct := types["b"]
	v, err := fixedBody(&ct, encodeValue(ct, mustHostDecimal(t, ct.Host, "-12.345"))[1:])
	if err != nil || v.kind != ValHost || v.String() != "-12.345" {
		t.Fatalf("slot round trip: %v %v", v, err)
	}
}

func mustHostDecimal(t *testing.T, e *hostTypeEntry, s string) Value {
	t.Helper()
	d, err := ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return hostClassValueOf(e, DecimalValue(d))
}

// The directory records bit 7 for a type naming decimal_io only, and a reader refuses it elsewhere.
func TestHostDecimalSlotDirectoryFlag(t *testing.T) {
	env := decSlotEnv(t, 1, false)
	m2, m3 := env.hosts.hostType("money2"), env.hosts.hostType("money3")
	if !m2.decPack || m3.decPack || entryDirIdent(m2).flags != hostFlagDecPack || entryDirIdent(m3).flags != 0 {
		t.Fatalf("flags: money2 %#x money3 %#x", entryDirIdent(m2).flags, entryDirIdent(m3).flags)
	}
	body := typeDirEntryBody(entryDirIdent(m2), nil)
	if s, err := decodeTypeDirEntry("money2", body); err != nil || s.flags&hostFlagDecPack == 0 {
		t.Fatalf("decode: %v", err)
	}
	for _, bad := range []typeDirIdent{
		{name: "x", componentID: "c", version: 1, classCode: layoutClasses[layoutVarbytes].code, flags: hostFlagDecPack},
		{name: "x", componentID: "c", version: 1, classCode: layoutClasses[layoutInt64].code, flags: hostFlagDecPack},
		{name: "decimal", version: 1, classCode: layoutClasses[layoutDecimal].code, flags: hostFlagDecPack},
	} {
		if _, err := decodeTypeDirEntry(bad.name, typeDirEntryBody(bad, nil)); err == nil || !strings.Contains(err.Error(), "invalid flags") {
			t.Fatalf("%+v: %v, want invalid flags", bad, err)
		}
	}
	// A use of a bit-7 type whose typmod is no numeric(p,s) packing is XX001.
	ld := &typeDirLoad{slots: []*typeDirSlot{{typeDirIdent: entryDirIdent(m2), typmods: map[int32]bool{}}}}
	for _, tm := range []int32{0, 1001 << 16, 1<<16 | 0x1000} {
		buf := appendU32(appendU16(nil, 0), uint32(tm))
		pos := 0
		if _, _, err := ld.readType(buf, &pos); err == nil || !strings.Contains(err.Error(), "invalid type modifier") {
			t.Fatalf("typmod %#x: %v, want XX001", tm, err)
		}
	}
}

// A file written with money2(p,s) slots decodes them on reopen; without the registration, or under a
// money2 with its own typmod, the type is unavailable (the latter by layout) and the file still opens.
func TestHostDecimalSlotReopen(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/d.jed"
	db, err := Create(path, CreateOptions{Open: OpenOptions{Environment: decSlotEnv(t, 1, false), SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, m money2(8,2), w money2(30,4), n i32)",
		"INSERT INTO t VALUES (1, '12.345', '-1.23456', 10), (2, NULL, '99999999999999999999999999.9999', 20), (3, '-999999.99', NULL, 30)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"SELECT id, m, w FROM t ORDER BY m NULLS FIRST": "2|NULL|99999999999999999999999999.9999; 3|-999999.99|NULL; 1|12.35|-1.2346",
		"SELECT sum(n) FROM t":                          "60",
	}
	for _, tc := range []struct {
		env    *Environment
		reason string
	}{
		{decSlotEnv(t, 1, false), ""},
		{nil, "it is not registered"},
		{decSlotEnv(t, 1, true), "the database was written with layout decimal with numeric(p,s) slots, but layout decimal is registered"},
	} {
		db, err := Open(path, OpenOptions{Environment: tc.env, SkipFsync: true})
		if err != nil {
			t.Fatal(err)
		}
		for sql, w := range want {
			_, err := db.Query(ctx, sql)
			if tc.reason != "" && strings.Contains(sql, "m, w") {
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("%s: %v, want XX002 %q", sql, err, tc.reason)
				}
				continue
			}
			if got := queryJoinedInternal(t, db, sql); got != w {
				t.Fatalf("%s: got %s, want %s", sql, got, w)
			}
		}
		rep, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{Level: IntegrityFull})
		if err != nil || !rep.OK() {
			t.Fatalf("integrity: %v %+v", err, rep.Findings)
		}
		db.Close()
	}
}
