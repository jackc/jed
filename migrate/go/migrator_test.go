package migrate

import (
	"context"
	"errors"
	"reflect"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// memDB returns a fresh in-memory jed database (design.md §10 — tests are fast and hermetic,
// no filesystem needed).
func memDB(t *testing.T) *jed.Database {
	t.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// tableNames lists the database's user tables via SQL — the jed_ catalog relations are the
// introspection surface (introspection.md §6); a host reads the schema through them, there is no
// host-API convenience. Names come back ORDER BY name (byte order == the old lowercased order for
// these lowercase names).
func tableNames(t *testing.T, db *jed.Database) []string {
	t.Helper()
	rows, err := db.Query(context.Background(), "SELECT name FROM jed_tables ORDER BY name")
	if err != nil {
		t.Fatalf("SELECT FROM jed_tables: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		name, err := rows.Text(0)
		if err != nil {
			t.Fatalf("read jed_tables.name: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate jed_tables: %v", err)
	}
	return names
}

func newBlogMigrator(t *testing.T, db *jed.Database) *Migrator {
	t.Helper()
	migrations, err := LoadMigrations(blogDir)
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	m, err := NewMigrator(db, migrations, Options{})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestMigrateUpThenDownRoundTrips(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)

	// Before anything runs, the version is 0 and only the version table exists.
	if v, err := m.CurrentVersion(); err != nil || v != 0 {
		t.Fatalf("initial version = %d, %v; want 0, nil", v, err)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version"}) {
		t.Fatalf("after ensure, tables = %v; want [schema_version]", got)
	}

	// Migrate all the way up.
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate up: %v", err)
	}
	if v, err := m.CurrentVersion(); err != nil || v != 3 {
		t.Fatalf("version after up = %d, %v; want 3, nil", v, err)
	}
	want := []string{"posts", "schema_version", "users"}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables after up = %v; want %v", got, want)
	}

	// Migrate all the way back down.
	if err := m.MigrateTo(0); err != nil {
		t.Fatalf("MigrateTo(0): %v", err)
	}
	if v, err := m.CurrentVersion(); err != nil || v != 0 {
		t.Fatalf("version after down = %d, %v; want 0, nil", v, err)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version"}) {
		t.Fatalf("tables after down = %v; want [schema_version]", got)
	}

	// And back up again — proves the down halves truly reversed the schema.
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate up again: %v", err)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables after second up = %v; want %v", got, want)
	}
}

func TestMigrateStepwise(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)

	for target := 1; target <= 3; target++ {
		if err := m.MigrateTo(target); err != nil {
			t.Fatalf("MigrateTo(%d): %v", target, err)
		}
		if v, _ := m.CurrentVersion(); v != target {
			t.Fatalf("after MigrateTo(%d), version = %d", target, v)
		}
	}
	// Data seeded by 001 is present (the multi-statement up half ran).
	rows, err := db.Query(context.Background(), "select count(*) from users")
	if err != nil {
		t.Fatalf("query users: %v", err)
	}
	defer rows.Close()
	rows.Next()
	if n, _ := rows.Int(0); n != 2 {
		t.Fatalf("users count = %d, want 2", n)
	}
}

func TestMigrateFastPathNoop(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	// Migrating to the same version again is a no-op success.
	if err := m.MigrateTo(3); err != nil {
		t.Fatalf("MigrateTo(3) again: %v", err)
	}
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate again: %v", err)
	}
}

func TestBadVersionTarget(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)
	var bv *BadVersion
	if err := m.MigrateTo(4); !errors.As(err, &bv) {
		t.Fatalf("MigrateTo(4) error = %v; want *BadVersion", err)
	}
	if err := m.MigrateTo(-1); !errors.As(err, &bv) {
		t.Fatalf("MigrateTo(-1) error = %v; want *BadVersion", err)
	}
}

func TestIrreversibleMigrationDownFails(t *testing.T) {
	db := memDB(t)
	migrations, err := LoadMigrations(irreversibleDir)
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	m, err := NewMigrator(db, migrations, Options{})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(); err != nil { // up to 2 is fine
		t.Fatalf("Migrate up: %v", err)
	}
	if v, _ := m.CurrentVersion(); v != 2 {
		t.Fatalf("version = %d, want 2", v)
	}
	// Migrating down through the irreversible 002 fails, and the version is unmoved.
	var im *IrreversibleMigration
	if err := m.MigrateTo(0); !errors.As(err, &im) {
		t.Fatalf("MigrateTo(0) error = %v; want *IrreversibleMigration", err)
	}
	if v, _ := m.CurrentVersion(); v != 2 {
		t.Fatalf("version after failed down = %d, want 2 (unmoved)", v)
	}
}

func TestMigrationErrorCarriesContext(t *testing.T) {
	db := memDB(t)
	// A hand-built migration whose up half references a nonexistent table — fails at run time.
	migrations := []Migration{{
		Sequence: 1,
		Name:     "001_bad",
		Up:       "create table ok (id bigint primary key);\ninsert into nope (id) values (1);",
	}}
	m, err := NewMigrator(db, migrations, Options{})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()

	err = m.Migrate()
	var me *MigrationError
	if !errors.As(err, &me) {
		t.Fatalf("Migrate error = %v (%T); want *MigrationError", err, err)
	}
	if me.Name != "001_bad" || me.Direction != "up" {
		t.Errorf("MigrationError name/direction = %q/%q", me.Name, me.Direction)
	}
	if me.SQLState() != "42P01" { // undefined table
		t.Errorf("SQLState = %q, want 42P01", me.SQLState())
	}
	if me.Statement == "" {
		t.Errorf("MigrationError.Statement is empty; want the failing statement text")
	}
	// The failed step rolled back: no version table advance, and the "ok" table is gone.
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Errorf("version after failed migration = %d, want 0 (rolled back)", v)
	}
	for _, name := range tableNames(t, db) {
		if name == "ok" {
			t.Errorf("table 'ok' persisted; the failed step should have rolled back")
		}
	}
}

func TestInScriptTransactionControlIsRejected(t *testing.T) {
	db := memDB(t)
	migrations, err := LoadMigrations("../testdata/tx_control")
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	m, err := NewMigrator(db, migrations, Options{})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()

	err = m.Migrate()
	var me *MigrationError
	if !errors.As(err, &me) {
		t.Fatalf("Migrate error = %v (%T); want *MigrationError", err, err)
	}
	if me.SQLState() != "0A000" { // feature_not_supported — transaction control inside a script
		t.Errorf("SQLState = %q, want 0A000", me.SQLState())
	}
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Errorf("version = %d, want 0 (rolled back)", v)
	}
}

func TestStatus(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)
	s, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if s != (Status{Current: 0, Target: 3, Pending: 3}) {
		t.Fatalf("initial status = %+v, want {0 3 3}", s)
	}
	if err := m.MigrateTo(2); err != nil {
		t.Fatalf("MigrateTo(2): %v", err)
	}
	s, _ = m.Status()
	if s != (Status{Current: 2, Target: 3, Pending: 1}) {
		t.Fatalf("status = %+v, want {2 3 1}", s)
	}
}

func TestCustomVersionTable(t *testing.T) {
	db := memDB(t)
	migrations, _ := LoadMigrations(blogDir)
	m, err := NewMigrator(db, migrations, Options{VersionTable: "migration_state"})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()
	if err := m.MigrateTo(1); err != nil {
		t.Fatalf("MigrateTo(1): %v", err)
	}
	// The custom table exists and holds the version; the default one does not.
	names := tableNames(t, db)
	var hasCustom, hasDefault bool
	for _, n := range names {
		if n == "migration_state" {
			hasCustom = true
		}
		if n == "schema_version" {
			hasDefault = true
		}
	}
	if !hasCustom || hasDefault {
		t.Fatalf("tables = %v; want migration_state present and schema_version absent", names)
	}
}

func TestInvalidVersionTableName(t *testing.T) {
	db := memDB(t)
	migrations, _ := LoadMigrations(blogDir)
	if _, err := NewMigrator(db, migrations, Options{VersionTable: "bad name; drop table x"}); err == nil {
		t.Fatal("expected an error for an invalid version table name")
	}
}

func TestSetVersionAdoptsExistingDatabase(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)
	// The database already has migration 001's schema, built outside the migrator.
	if _, err := db.ExecuteScript(context.Background(), m.Migrations()[0].Up); err != nil {
		t.Fatalf("pre-build schema: %v", err)
	}
	// Baseline at 1: records the version and runs nothing.
	if err := m.SetVersion(1); err != nil {
		t.Fatalf("SetVersion(1): %v", err)
	}
	if v, err := m.CurrentVersion(); err != nil || v != 1 {
		t.Fatalf("version after SetVersion(1) = %d, %v; want 1, nil", v, err)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version", "users"}) {
		t.Fatalf("tables after SetVersion(1) = %v; want [schema_version users]", got)
	}
	// Migrating from the baseline applies only 002 and 003.
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate after baseline: %v", err)
	}
	want := []string{"posts", "schema_version", "users"}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables after Migrate = %v; want %v", got, want)
	}
	// Setting the version back to 0 runs no down migration either.
	if err := m.SetVersion(0); err != nil {
		t.Fatalf("SetVersion(0): %v", err)
	}
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Fatalf("version after SetVersion(0) = %d, want 0", v)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables after SetVersion(0) = %v; want %v (unchanged)", got, want)
	}
}

func TestSetVersionRangeAndRepair(t *testing.T) {
	db := memDB(t)
	m := newBlogMigrator(t, db)
	var bv *BadVersion
	for _, v := range []int{4, -1} {
		if err := m.SetVersion(v); !errors.As(err, &bv) || bv.Whence != "target" {
			t.Fatalf("SetVersion(%d) error = %v; want *BadVersion (target)", v, err)
		}
	}
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Fatalf("version after rejected SetVersion = %d, want 0 (unmoved)", v)
	}
	// A version table outside 0 … N blocks MigrateTo but not SetVersion, which repairs it.
	if _, err := db.ExecuteScript(context.Background(), "update schema_version set version = 99"); err != nil {
		t.Fatalf("corrupt version: %v", err)
	}
	if err := m.Migrate(); !errors.As(err, &bv) || bv.Whence != "database" {
		t.Fatalf("Migrate error = %v; want *BadVersion (database)", err)
	}
	if err := m.SetVersion(3); err != nil {
		t.Fatalf("SetVersion(3): %v", err)
	}
	if s, _ := m.Status(); s != (Status{Current: 3, Target: 3, Pending: 0}) {
		t.Fatalf("status after repair = %+v, want {3 3 0}", s)
	}
}

// startEvent is one recorded OnStart call.
type startEvent struct {
	Sequence  int
	Name      string
	Direction string
	SQL       string
}

func TestOnStartReportsEachStep(t *testing.T) {
	db := memDB(t)
	migrations, err := LoadMigrations(blogDir)
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	var events []startEvent
	m, err := NewMigrator(db, migrations, Options{OnStart: func(sequence int, name, direction, sql string) {
		events = append(events, startEvent{sequence, name, direction, sql})
	}})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()
	mg := m.Migrations()

	// Up 0 → 3: one call per step, in order, each with that migration's up half.
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	want := []startEvent{
		{1, mg[0].Name, "up", mg[0].Up},
		{2, mg[1].Name, "up", mg[1].Up},
		{3, mg[2].Name, "up", mg[2].Up},
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("up events = %+v; want %+v", events, want)
	}

	// The already-at-target fast path and a refused target run no step, so no call.
	events = nil
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate (no-op): %v", err)
	}
	var bv *BadVersion
	if err := m.MigrateTo(4); !errors.As(err, &bv) {
		t.Fatalf("MigrateTo(4) error = %v; want *BadVersion", err)
	}
	if err := m.SetVersion(3); err != nil {
		t.Fatalf("SetVersion(3): %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("events for no-op / refused / set-version = %+v; want none", events)
	}

	// Down 3 → 1: each step reports the migration being reversed (its own sequence) and its
	// down half.
	if err := m.MigrateTo(1); err != nil {
		t.Fatalf("MigrateTo(1): %v", err)
	}
	want = []startEvent{
		{3, mg[2].Name, "down", mg[2].Down},
		{2, mg[1].Name, "down", mg[1].Down},
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("down events = %+v; want %+v", events, want)
	}
}

func TestOnStartSkipsRefusedIrreversibleStepAndPrecedesFailure(t *testing.T) {
	db := memDB(t)
	migrations, err := LoadMigrations(irreversibleDir)
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	var events []startEvent
	m, err := NewMigrator(db, migrations, Options{OnStart: func(sequence int, name, direction, sql string) {
		events = append(events, startEvent{sequence, name, direction, sql})
	}})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m.Close()
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	// The down through the irreversible 002 is refused before the step starts: no call.
	events = nil
	var im *IrreversibleMigration
	if err := m.MigrateTo(0); !errors.As(err, &im) {
		t.Fatalf("MigrateTo(0) error = %v; want *IrreversibleMigration", err)
	}
	if len(events) != 0 {
		t.Fatalf("events for refused irreversible down = %+v; want none", events)
	}

	// A step that then fails was already reported.
	bad := []Migration{{Sequence: 1, Name: "001_bad", Up: "insert into nope (id) values (1);"}}
	m2, err := NewMigrator(memDB(t), bad, Options{OnStart: func(sequence int, name, direction, sql string) {
		events = append(events, startEvent{sequence, name, direction, sql})
	}})
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer m2.Close()
	var me *MigrationError
	if err := m2.Migrate(); !errors.As(err, &me) {
		t.Fatalf("Migrate error = %v; want *MigrationError", err)
	}
	want := []startEvent{{1, "001_bad", "up", bad[0].Up}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events for failing step = %+v; want %+v", events, want)
	}
}

const allOrNothingDir = "../testdata/all_or_nothing"

// newDirMigrator loads dir and builds a Migrator over db with opts, closed at test cleanup.
func newDirMigrator(t *testing.T, db *jed.Database, dir string, opts Options) *Migrator {
	t.Helper()
	migrations, err := LoadMigrations(dir)
	if err != nil {
		t.Fatalf("LoadMigrations(%s): %v", dir, err)
	}
	m, err := NewMigrator(db, migrations, opts)
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestSingleTransactionRoundTrips(t *testing.T) {
	db := memDB(t)
	var events []startEvent
	m := newDirMigrator(t, db, blogDir, Options{
		SingleTransaction: true,
		OnStart: func(sequence int, name, direction, sql string) {
			events = append(events, startEvent{sequence, name, direction, sql})
		},
	})
	mg := m.Migrations()

	// Up 0 → 3 in one transaction: OnStart still fires once per step, in walk order.
	if err := m.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if v, _ := m.CurrentVersion(); v != 3 {
		t.Fatalf("version = %d, want 3", v)
	}
	want := []string{"posts", "schema_version", "users"}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables = %v; want %v", got, want)
	}
	wantEvents := []startEvent{
		{1, mg[0].Name, "up", mg[0].Up},
		{2, mg[1].Name, "up", mg[1].Up},
		{3, mg[2].Name, "up", mg[2].Up},
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("up events = %+v; want %+v", events, wantEvents)
	}

	// The fast path runs nothing.
	events = nil
	if err := m.Migrate(); err != nil || len(events) != 0 {
		t.Fatalf("Migrate (no-op) = %v, events %+v; want nil, none", err, events)
	}

	// Down 3 → 0 in one transaction: each step reports the migration it reverses.
	if err := m.MigrateTo(0); err != nil {
		t.Fatalf("MigrateTo(0): %v", err)
	}
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Fatalf("version after down = %d, want 0", v)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version"}) {
		t.Fatalf("tables after down = %v; want [schema_version]", got)
	}
	wantEvents = []startEvent{
		{3, mg[2].Name, "down", mg[2].Down},
		{2, mg[1].Name, "down", mg[1].Down},
		{1, mg[0].Name, "down", mg[0].Down},
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("down events = %+v; want %+v", events, wantEvents)
	}
}

func TestSingleTransactionFailureRollsBackTheWholeRun(t *testing.T) {
	// Per step, the failing 003 leaves the database at 2.
	perStep := newDirMigrator(t, memDB(t), allOrNothingDir, Options{})
	var me *MigrationError
	if err := perStep.Migrate(); !errors.As(err, &me) {
		t.Fatalf("per-step Migrate error = %v; want *MigrationError", err)
	}
	if v, _ := perStep.CurrentVersion(); v != 2 {
		t.Fatalf("per-step version = %d, want 2", v)
	}

	// In one transaction, the same failure leaves the database at 0, with neither table.
	db := memDB(t)
	var events []startEvent
	m := newDirMigrator(t, db, allOrNothingDir, Options{
		SingleTransaction: true,
		OnStart: func(sequence int, name, direction, sql string) {
			events = append(events, startEvent{sequence, name, direction, sql})
		},
	})
	err := m.Migrate()
	if !errors.As(err, &me) {
		t.Fatalf("Migrate error = %v (%T); want *MigrationError", err, err)
	}
	if me.Name != "003_fill_parts" || me.Direction != "up" || me.SQLState() != "42P01" {
		t.Errorf("MigrationError = %q/%q/%q; want 003_fill_parts/up/42P01", me.Name, me.Direction, me.SQLState())
	}
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Fatalf("version = %d, want 0 (the whole run rolled back)", v)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version"}) {
		t.Fatalf("tables = %v; want [schema_version]", got)
	}
	// Every step that ran was reported; the last names the one that failed.
	if len(events) != 3 || events[2].Name != "003_fill_parts" {
		t.Fatalf("events = %+v; want steps 1, 2, 3", events)
	}
	// No transaction is left open: the migrator keeps working.
	if err := m.MigrateTo(2); err != nil {
		t.Fatalf("MigrateTo(2) after the failed run: %v", err)
	}
}

func TestSingleTransactionRefusesIrreversibleUpFront(t *testing.T) {
	// Per step, the down walk 2 → 0 commits 002's down, then refuses 001.
	perStep := newDirMigrator(t, memDB(t), allOrNothingDir, Options{})
	if err := perStep.MigrateTo(2); err != nil {
		t.Fatalf("per-step MigrateTo(2): %v", err)
	}
	var im *IrreversibleMigration
	if err := perStep.MigrateTo(0); !errors.As(err, &im) || im.Sequence != 1 {
		t.Fatalf("per-step MigrateTo(0) error = %v; want *IrreversibleMigration for 1", err)
	}
	if v, _ := perStep.CurrentVersion(); v != 1 {
		t.Fatalf("per-step version = %d, want 1", v)
	}

	// In one transaction it is refused before anything runs: no step, no OnStart call.
	db := memDB(t)
	var events []startEvent
	m := newDirMigrator(t, db, allOrNothingDir, Options{
		SingleTransaction: true,
		OnStart: func(sequence int, name, direction, sql string) {
			events = append(events, startEvent{sequence, name, direction, sql})
		},
	})
	if err := m.MigrateTo(2); err != nil {
		t.Fatalf("MigrateTo(2): %v", err)
	}
	events = nil
	if err := m.MigrateTo(0); !errors.As(err, &im) || im.Sequence != 1 || im.Name != "001_create_gadgets" {
		t.Fatalf("MigrateTo(0) error = %v; want *IrreversibleMigration for 001_create_gadgets", err)
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v; want none", events)
	}
	if v, _ := m.CurrentVersion(); v != 2 {
		t.Fatalf("version = %d, want 2 (unmoved)", v)
	}
	want := []string{"gadgets", "parts", "schema_version"}
	if got := tableNames(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables = %v; want %v", got, want)
	}
	// A down walk that stops above the irreversible migration still runs.
	if err := m.MigrateTo(1); err != nil {
		t.Fatalf("MigrateTo(1): %v", err)
	}
}

func TestSingleTransactionPanickingOnStartRollsBack(t *testing.T) {
	db := memDB(t)
	m := newDirMigrator(t, db, blogDir, Options{
		SingleTransaction: true,
		OnStart: func(sequence int, _, _, _ string) {
			if sequence == 2 {
				panic("boom")
			}
		},
	})
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("recovered %v; want the callback's panic", r)
			}
		}()
		_ = m.Migrate()
	}()
	// Step 1 ran inside the run's transaction, so it rolled back with it.
	if v, _ := m.CurrentVersion(); v != 0 {
		t.Fatalf("version = %d, want 0", v)
	}
	if got := tableNames(t, db); !reflect.DeepEqual(got, []string{"schema_version"}) {
		t.Fatalf("tables = %v; want [schema_version]", got)
	}
	// No transaction is left open: a run that stops short of step 2 commits.
	if err := m.MigrateTo(1); err != nil {
		t.Fatalf("MigrateTo(1) after the panic: %v", err)
	}
	if v, _ := m.CurrentVersion(); v != 1 {
		t.Fatalf("version = %d, want 1", v)
	}
}
