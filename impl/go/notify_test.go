package jed

// Change notifications — Database.DataVersion and the commit hook
// (spec/design/change-notifications.md). A host-API surface the corpus cannot reach (api.md is a
// per-core surface, conformance.md §1.2). One process opens a file once, so other processes'
// commits are the process corpus's change_notifications.process.toml. Mirrors
// impl/rust/tests/change_notifications.rs and impl/ts/tests/change_notifications.test.ts.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// renderCommitEvent renders an event as one line: `database txid tables [schema]`, `?` for unknown
// tables.
func renderCommitEvent(e CommitEvent) string {
	tables := "?"
	if e.TablesKnown {
		tables = "-"
		if len(e.Tables) > 0 {
			tables = strings.Join(e.Tables, ",")
		}
	}
	schema := ""
	if e.SchemaChanged {
		schema = " schema"
	}
	return fmt.Sprintf("%s %d %s%s", e.Database, e.Txid, tables, schema)
}

// eventLog records a hook's events; take drains it.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) push(e CommitEvent) {
	l.mu.Lock()
	l.events = append(l.events, renderCommitEvent(e))
	l.mu.Unlock()
}

func (l *eventLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func (l *eventLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.events
	l.events = nil
	return out
}

// recordEvents installs a recording hook.
func recordEvents(db *Database) *eventLog {
	log := &eventLog{}
	db.SetCommitHook(log.push)
	return log
}

func notifyMemory(t *testing.T) *Database {
	t.Helper()
	db, err := CreateMemory(MemoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func notifyExec(t *testing.T, q interface {
	Exec(context.Context, string, ...any) (Result, error)
}, sql string,
) {
	t.Helper()
	if _, err := q.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func dataVersion(t *testing.T, db *Database, name string) uint64 {
	t.Helper()
	v, err := db.DataVersion(name)
	if err != nil {
		t.Fatalf("DataVersion(%q): %v", name, err)
	}
	return v
}

func expectEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("events:\n got %q\nwant %q", got, want)
	}
}

func dataVersionCode(t *testing.T, db *Database, name string) string {
	t.Helper()
	_, err := db.DataVersion(name)
	e, ok := err.(*EngineError)
	if !ok {
		t.Fatalf("DataVersion(%q): want an engine error, got %v", name, err)
	}
	return e.Code()
}

func TestCommitsReportTheirTables(t *testing.T) {
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY, v i64)")
	notifyExec(t, db, "CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)")
	notifyExec(t, db, "CREATE SEQUENCE s")
	base := dataVersion(t, db, "main")
	log := recordEvents(db)

	notifyExec(t, db, "INSERT INTO t VALUES (1, 1), (2, 2)")
	notifyExec(t, db, "INSERT INTO u VALUES (10, 1)")
	// A zero-row delete is an unchanged commit: no event, no new version.
	notifyExec(t, db, "DELETE FROM t WHERE id = 99")
	// Assigning a row its own value still rewrites it.
	notifyExec(t, db, "UPDATE t SET v = v WHERE id = 2")
	// A foreign-key cascade changes the referencing table too.
	notifyExec(t, db, "DELETE FROM t WHERE id = 1")
	// A catalog-only change lists no table.
	notifyExec(t, db, "CREATE INDEX t_v ON t (v)")
	// A sequence-only commit lists nothing.
	notifyExec(t, db, "SELECT nextval('s')")
	notifyExec(t, db, "ALTER TABLE u RENAME TO w")
	notifyExec(t, db, "DROP TABLE w")
	notifyExec(t, db, "DELETE FROM t")
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d t", base+1),
		fmt.Sprintf("main %d u", base+2),
		fmt.Sprintf("main %d t", base+3),
		fmt.Sprintf("main %d t,u", base+4),
		fmt.Sprintf("main %d - schema", base+5),
		fmt.Sprintf("main %d -", base+6),
		fmt.Sprintf("main %d u,w schema", base+7),
		fmt.Sprintf("main %d w schema", base+8),
		fmt.Sprintf("main %d t", base+9),
	)
	if v := dataVersion(t, db, "main"); v != base+9 {
		t.Fatalf("DataVersion = %d, want %d", v, base+9)
	}
}

// TestTruncateReportsTheTablesThatHeldRows: §2.1 lists a truncated table only when it held rows, one
// CASCADE added included, and never as a schema change.
func TestTruncateReportsTheTablesThatHeldRows(t *testing.T) {
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY, v i64 UNIQUE)")
	notifyExec(t, db, "CREATE TABLE u (id serial PRIMARY KEY, t_id i64 REFERENCES t)")
	notifyExec(t, db, "CREATE TABLE empty (id i64 PRIMARY KEY, t_id i64 REFERENCES t)")
	notifyExec(t, db, "INSERT INTO t VALUES (1, 1), (2, 2)")
	notifyExec(t, db, "INSERT INTO u (t_id) VALUES (1)")
	base := dataVersion(t, db, "main")
	log := recordEvents(db)

	notifyExec(t, db, "TRUNCATE t CASCADE")
	// An empty table is an unchanged commit.
	notifyExec(t, db, "TRUNCATE t, u, empty")
	notifyExec(t, db, "INSERT INTO u (t_id) VALUES (NULL)")
	notifyExec(t, db, "TRUNCATE u RESTART IDENTITY")
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d t,u", base+1),
		fmt.Sprintf("main %d u", base+2),
		fmt.Sprintf("main %d u", base+3),
	)
}

func TestSequenceDDLChangesTheSchemaAndItsCounterDoesNot(t *testing.T) {
	db := notifyMemory(t)
	base := dataVersion(t, db, "main")
	log := recordEvents(db)
	notifyExec(t, db, "CREATE SEQUENCE s")
	notifyExec(t, db, "SELECT nextval('s')")
	notifyExec(t, db, "SELECT setval('s', 10)")
	notifyExec(t, db, "ALTER SEQUENCE s RESTART")
	notifyExec(t, db, "ALTER SEQUENCE s INCREMENT BY 2")
	notifyExec(t, db, "ALTER SEQUENCE s RENAME TO s2")
	notifyExec(t, db, "DROP SEQUENCE s2")
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d - schema", base+1),
		fmt.Sprintf("main %d -", base+2),
		fmt.Sprintf("main %d -", base+3),
		fmt.Sprintf("main %d -", base+4),
		fmt.Sprintf("main %d - schema", base+5),
		fmt.Sprintf("main %d - schema", base+6),
		fmt.Sprintf("main %d - schema", base+7),
	)
}

func TestABlockReportsOnceAndARollbackNotAtAll(t *testing.T) {
	ctx := context.Background()
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE b (id i64 PRIMARY KEY)")
	notifyExec(t, db, "CREATE TABLE a (id i64 PRIMARY KEY)")
	base := dataVersion(t, db, "main")
	log := recordEvents(db)
	s, err := db.Session(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tx, err := s.Begin(ctx, TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	notifyExec(t, s, "INSERT INTO b VALUES (1)")
	notifyExec(t, s, "INSERT INTO a VALUES (1)")
	notifyExec(t, s, "CREATE TABLE c (id i64 PRIMARY KEY)")
	// Nothing is delivered while the block is open.
	expectEvents(t, log.take())
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, log.take(), fmt.Sprintf("main %d a,b,c schema", base+1))

	tx, err = s.Begin(ctx, TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	notifyExec(t, s, "INSERT INTO a VALUES (2)")
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// A writable CTE and an empty block.
	notifyExec(t, s, "WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x")
	tx, err = s.Begin(ctx, TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, log.take(), fmt.Sprintf("main %d a,b", base+2))
	if v := dataVersion(t, db, "main"); v != base+2 {
		t.Fatalf("DataVersion = %d, want %d", v, base+2)
	}
}

func TestMainAndAnAttachmentCommitTogether(t *testing.T) {
	ctx := context.Background()
	db := notifyMemory(t)
	if err := db.Attach(ctx, "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY)")
	notifyExec(t, db, "CREATE TABLE aux.x (id i64 PRIMARY KEY)")
	main := dataVersion(t, db, "main")
	aux := dataVersion(t, db, "aux")
	log := recordEvents(db)
	err := db.BeginFunc(ctx, TxOptions{}, func(tx *Transaction) error {
		if _, err := tx.Exec(ctx, "INSERT INTO aux.x VALUES (1)"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO t VALUES (1)")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	notifyExec(t, db, "INSERT INTO aux.x VALUES (2)")
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d t", main+1),
		fmt.Sprintf("aux %d x", aux+1),
		fmt.Sprintf("aux %d x", aux+2),
	)
	if v := dataVersion(t, db, "aux"); v != aux+2 {
		t.Fatalf("DataVersion(aux) = %d, want %d", v, aux+2)
	}
	for _, name := range []string{"temp", "nope"} {
		if code := dataVersionCode(t, db, name); code != "42704" {
			t.Fatalf("DataVersion(%q) code %s, want 42704", name, code)
		}
	}
	if err := db.Detach("aux"); err != nil {
		t.Fatal(err)
	}
	if code := dataVersionCode(t, db, "aux"); code != "42704" {
		t.Fatalf("DataVersion(aux) after detach code %s, want 42704", code)
	}
}

func TestAHookMayCommitAndItsEventsFollow(t *testing.T) {
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY)")
	notifyExec(t, db, "CREATE TABLE audit (n i64)")
	base := dataVersion(t, db, "main")
	log := &eventLog{}
	var hookErr error
	db.SetCommitHook(func(e CommitEvent) {
		log.push(e)
		if e.TablesKnown && slices.Equal(e.Tables, []string{"t"}) {
			if _, err := db.Exec(context.Background(), "INSERT INTO audit VALUES (1)"); err != nil {
				hookErr = err
			}
			// Delivered after this hook returns, not inside it.
			if n := log.len(); n != 1 && hookErr == nil {
				hookErr = fmt.Errorf("the hook's own commit was delivered inside it (%d events)", n)
			}
		}
	})
	notifyExec(t, db, "INSERT INTO t VALUES (1)")
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d t", base+1),
		fmt.Sprintf("main %d audit", base+2),
	)
}

func TestReplacingAndRemovingTheHook(t *testing.T) {
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY)")
	first := recordEvents(db)
	notifyExec(t, db, "INSERT INTO t VALUES (1)")
	second := recordEvents(db)
	notifyExec(t, db, "INSERT INTO t VALUES (2)")
	db.SetCommitHook(nil)
	notifyExec(t, db, "INSERT INTO t VALUES (3)")
	// Each hook saw only the commits made while it was installed.
	if n := len(first.take()); n != 1 {
		t.Fatalf("first hook saw %d events, want 1", n)
	}
	if n := len(second.take()); n != 1 {
		t.Fatalf("second hook saw %d events, want 1", n)
	}
}

// A hook that panics fails the call that was delivering, not the commit; the next delivery point
// delivers what follows.
func TestAPanickingHookLeavesLaterEventsQueued(t *testing.T) {
	db := notifyMemory(t)
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY)")
	base := dataVersion(t, db, "main")
	log := &eventLog{}
	db.SetCommitHook(func(e CommitEvent) {
		if e.Txid == base+1 {
			panic("hook failure")
		}
		log.push(e)
	})
	func() {
		defer func() {
			if r := recover(); r != "hook failure" {
				t.Fatalf("recovered %v, want the hook's panic", r)
			}
		}()
		notifyExec(t, db, "INSERT INTO t VALUES (1)")
	}()
	notifyExec(t, db, "INSERT INTO t VALUES (2)")
	expectEvents(t, log.take(), fmt.Sprintf("main %d t", base+2))
	if v := dataVersion(t, db, "main"); v != base+2 {
		t.Fatalf("DataVersion = %d, want %d", v, base+2)
	}
}

func TestCompactionIsNotReported(t *testing.T) {
	db := createCompactFile(t, filepath.Join(t.TempDir(), "notify-compact.jed"))
	t.Cleanup(func() { _ = db.Close() })
	notifyExec(t, db, "CREATE TABLE t (id i64 PRIMARY KEY)")
	base := dataVersion(t, db, "main")
	log := recordEvents(db)
	notifyExec(t, db, "INSERT INTO t VALUES (1)")
	if err := db.Compact(context.Background(), "main"); err != nil {
		t.Fatalf("compact: %v", err)
	}
	// The compaction advances the version but is no commit the hook hears of.
	if v := dataVersion(t, db, "main"); v != base+2 {
		t.Fatalf("data version %d, want %d", v, base+2)
	}
	notifyExec(t, db, "INSERT INTO t VALUES (2)")
	expectEvents(t, log.take(),
		fmt.Sprintf("main %d t", base+1),
		fmt.Sprintf("main %d t", base+3))
}

// recordingNotifier is a notifier with a recording hook, starting from main at txid 3.
func recordingNotifier() (*notifier, *[]string) {
	n := &notifier{}
	var events []string
	n.setHook(func(e CommitEvent) { events = append(events, renderCommitEvent(e)) }, []dbTxid{{database: "main", txid: 3}})
	return n, &events
}

// A stale connection closed after a reconnect does not end the new connection's watch
// (spec/pageservice/README.md §3.8): a begin then still leaves main to the notices.
func TestOnlyTheWatchingConnectionEndsTheWatch(t *testing.T) {
	n, events := recordingNotifier()
	n.watchStarted(5, true, 2)
	n.watchEndedBy(1)
	n.observed([]dbTxid{{database: "main", txid: 6}})
	n.foreign("main", 6, []string{"t"}, true, false)
	n.watchEndedBy(2)
	n.observed([]dbTxid{{database: "main", txid: 7}})
	n.deliver()
	if got, want := strings.Join(*events, "; "), "main 5 ? schema; main 6 t; main 7 ? schema"; got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}

// A hook just installed starts from the watch's txid without reporting the commits before it.
func TestANewWatchReportsNoGap(t *testing.T) {
	n, events := recordingNotifier()
	n.watchStarted(9, false, 1)
	n.foreign("main", 9, []string{}, true, false)
	n.foreign("main", 10, []string{}, true, true)
	n.deliver()
	if got, want := strings.Join(*events, "; "), "main 10 - schema"; got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}
