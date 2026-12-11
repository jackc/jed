//go:build jedtooling

package main

// The concurrency schedule runner (spec/design/concurrency-testing.md §4). A `.test` file carrying
// a `# format: concurrency` header is an explicit total order over named read/write SESSIONS opened
// on one Database. Because jed read results depend only on the logical order of commits and
// pin-points — never on timing (concurrency-testing.md §2) — executing the listed order yields the
// canonical, deterministic result every core must produce. Two execution modes share ONE parse:
//
//   - stepped-SEQUENTIAL (the binary's default): walk the steps on one goroutine. This DEFINES the
//     canonical output every core (including single-threaded TS) must reproduce.
//   - stepped-THREADED (opt-in, `go test -race`): one goroutine per session, the listed order
//     enforced by a turn token (the driver sends a command and waits for the worker's reply — and,
//     for an end step, joins the goroutine — before advancing). Same schedule, same deterministic
//     result, but every operation runs on a real goroutine against the shared handle, so the race
//     detector exercises the actual concurrency implementation (concurrency-testing.md §4.3). Driven
//     by concurrency_threaded_test.go.
//
// Layers 2 (gate-blocking) and 3 (parallel stress) are specified but not built here.
//
// The result grammar (statement / query, sortmodes, the R float tag) is reused verbatim from the
// sequential runner (main.go) — only the session control + state assertions are new.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

// memDB builds a fresh in-memory database, unwrapping the infallible CreateMemory
// (spec/design/api.md §2.1.1 — the in-memory create cannot fail, so the harness wraps it).
func memDB() *jed.Database {
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		panic("CreateMemory is infallible: " + err.Error())
	}
	return db
}

// scheduleDB builds the shared handle a schedule runs against, applying the file's handle-setup
// directives in file order (parseAttaches): each `# attach: <name>` attaches a fresh empty read-write
// in-memory database (spec/design/attached-databases.md §6 — the same host-API action the sequential
// runner applies, gated by harness.attach), and each `# max_storage_bytes: N [database]` sets that
// database's committed-storage limit (memory.md §8.1). The attachments are Database-scoped, so every
// session the schedule opens sees them (a reader pins the whole roots — main + attached — in one
// lock-free Load, §5); this is what lets a schedule assert cross-database snapshot isolation and the
// watermark over an attachment. Attaching is host-API, never SQL, so it happens here before any
// session opens, not as a schedule step.
func scheduleDB(header []string) *jed.Database {
	db := memDB()
	for _, line := range header {
		if name, ok := parseAttachDirective(line); ok {
			if err := db.Attach(context.Background(), name, jed.AttachMemory(), jed.AttachOptions{}); err != nil {
				panic("concurrency # attach: " + name + ": " + err.Error())
			}
		} else if bytes, name, ok := parseMaxStorageBytesDirective(line); ok {
			if err := db.SetMaxStorageBytes(name, specLimit(bytes)); err != nil {
				panic("concurrency # max_storage_bytes: " + name + ": " + err.Error())
			}
		}
	}
	return db
}

// parseAttaches collects a concurrency file's handle-setup directives, in order — each `# attach:
// <name>` (a database to attach) and `# max_storage_bytes: N [database]` (a committed-storage limit,
// memory.md §8.1) — applied to the shared handle before the schedule runs. Reuses the sequential
// runner's parsers, so both runners honor the directives identically (attached-databases.md §6).
func parseAttaches(text string) []string {
	var header []string
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "#") {
			continue
		}
		_, isAttach := parseAttachDirective(t)
		_, _, isLimit := parseMaxStorageBytesDirective(t)
		if isAttach || isLimit {
			header = append(header, t)
		}
	}
	return header
}

// isConcurrencyFormat reports whether text opts into the schedule format via a
// `# format: concurrency` header line. Any other (or absent) format is the sequential runner.
func isConcurrencyFormat(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "#") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "#"))
		if v, ok := strings.CutPrefix(rest, "format:"); ok {
			return strings.TrimSpace(v) == "concurrency"
		}
	}
	return false
}

// cRecord is one sqllogictest record body run via `on <sid>` (a statement or a query).
type cRecord struct {
	kind     string // "statement" | "query"
	expect   string // statement: "ok" | "error"
	code     string // statement error: the expected SQLSTATE
	coltypes string // query: the per-column render tags
	sortmode string // query: nosort | rowsort | valuesort
	sql      string
	expected []string // query: the expected rendered rows
}

// cStep is one step of a schedule — the parsed form both execution modes consume.
type cStep struct {
	kind       string // "open" | "on" | "commit" | "rollback" | "close" | "expect"
	sid        string
	mode       string  // open: read | write
	blocks     bool    // open write: the Layer 2 `blocks` annotation (the gate is currently held)
	rec        cRecord // on
	expectKind string  // expect: version | oldest_live
	expectVal  uint64
}

// cSession is one open handle in a schedule: a unified *jed.Session tagged with its session mode
// (so the end step dispatches commit vs. close — §2.4 folded ReadHandle/WriteHandle into one type).
type cSession struct {
	h    *jed.Session
	mode string
}

// execute runs sql against the session's handle through the TOTAL query seam, returning the cursor. A
// read session's writes are rejected with 25006 by the session itself (without poisoning it). Routing
// through the ergonomic Query (not a separate Execute) keeps the concurrency runner on the one
// production seam — and is watermark-neutral: a read session is pinned READ ONLY (its snapshot never
// re-pins), and a streaming cursor's transient reader-liveness pin is opened and released inside
// runRecord's drain, before the next `expect` step observes the watermark.
func (s *cSession) execute(sql string) (*jed.Rows, error) {
	return s.h.Query(context.Background(), sql)
}

// --- parsing (shared by both modes) ----------------------------------------------------------

// concurrencyDirectives are the line-leading keywords that bound a record body. Unlike the
// sequential format, a schedule does not separate records with blank lines, so an `on` record's SQL
// (and a query's expected rows) runs until the next directive, a blank line, or a comment.
var concurrencyDirectives = map[string]bool{
	"open": true, "on": true, "commit": true, "rollback": true, "close": true, "expect": true,
}

// isBoundary reports whether line ends the current record body: blank, a comment, or the start of
// the next schedule directive.
func isBoundary(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") {
		return true
	}
	fields := strings.Fields(t)
	return len(fields) > 0 && concurrencyDirectives[fields[0]]
}

// takeConcurrencySQL reads a statement's SQL body: lines from *i up to the next record boundary.
func takeConcurrencySQL(lines []string, i *int) string {
	var sql []string
	for *i < len(lines) && !isBoundary(lines[*i]) {
		sql = append(sql, lines[*i])
		*i++
	}
	return strings.Join(sql, "\n")
}

// takeConcurrencyQuery reads a query body: SQL up to the `----` separator, then expected rows up to
// the next record boundary.
func takeConcurrencyQuery(lines []string, i *int) (sql string, expected []string) {
	var body []string
	for *i < len(lines) {
		if strings.TrimSpace(lines[*i]) == "----" {
			*i++
			break
		}
		body = append(body, lines[*i])
		*i++
	}
	for *i < len(lines) && !isBoundary(lines[*i]) {
		expected = append(expected, strings.TrimSpace(lines[*i]))
		*i++
	}
	return strings.Join(body, "\n"), expected
}

// parseRecord parses one `on <sid> <record>` body (the record kind + its SQL/expected rows),
// advancing *i past it.
func parseRecord(rec, lines []string, i *int) (cRecord, error) {
	switch rec[0] {
	case "statement":
		expect := ""
		if len(rec) > 1 {
			expect = rec[1]
		}
		code := ""
		if len(rec) > 2 {
			code = rec[2]
		}
		return cRecord{kind: "statement", expect: expect, code: code, sql: takeConcurrencySQL(lines, i)}, nil
	case "query":
		coltypes := ""
		if len(rec) > 1 {
			coltypes = rec[1]
		}
		sortmode := "nosort"
		if len(rec) > 2 {
			sortmode = rec[2]
		}
		sql, expected := takeConcurrencyQuery(lines, i)
		return cRecord{kind: "query", coltypes: coltypes, sortmode: sortmode, sql: sql, expected: expected}, nil
	default:
		return cRecord{}, fmt.Errorf("unknown record kind %q", rec[0])
	}
}

// parseSchedule parses a `# format: concurrency` file into its schedule (the steps both modes run).
func parseSchedule(text string) ([]cStep, error) {
	lines := strings.Split(text, "\n")
	var steps []cStep
	i := 0
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			i++
			continue
		}
		fields := strings.Fields(line)
		switch fields[0] {
		case "open":
			if len(fields) < 3 {
				return nil, fmt.Errorf("open needs `<sid> read|write|autocommit [blocks]`: %q", line)
			}
			// An optional 4th token is the Layer 2 `blocks` annotation (a writer-open on a held gate).
			blocks := false
			if len(fields) > 3 {
				if fields[3] != "blocks" {
					return nil, fmt.Errorf("unknown open annotation %q (want `blocks`): %q", fields[3], line)
				}
				blocks = true
			}
			steps = append(steps, cStep{kind: "open", sid: fields[1], mode: fields[2], blocks: blocks})
			i++
		case "commit", "rollback", "close":
			if len(fields) < 2 {
				return nil, fmt.Errorf("%s needs a session id: %q", fields[0], line)
			}
			steps = append(steps, cStep{kind: fields[0], sid: fields[1]})
			i++
		case "expect":
			if len(fields) < 3 {
				return nil, fmt.Errorf("expect needs `version|oldest_live <n>`: %q", line)
			}
			want, err := strconv.ParseUint(fields[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("expect value not a uint: %q", line)
			}
			if fields[1] != "version" && fields[1] != "oldest_live" {
				return nil, fmt.Errorf("unknown expect kind %q (want version|oldest_live)", fields[1])
			}
			steps = append(steps, cStep{kind: "expect", expectKind: fields[1], expectVal: want})
			i++
		case "on":
			if len(fields) < 3 {
				return nil, fmt.Errorf("on needs `<sid> <record>`: %q", line)
			}
			sid := fields[1]
			i++
			rec, err := parseRecord(fields[2:], lines, &i)
			if err != nil {
				return nil, err
			}
			steps = append(steps, cStep{kind: "on", sid: sid, rec: rec})
		default:
			return nil, fmt.Errorf("unknown concurrency directive %q", fields[0])
		}
	}
	return steps, nil
}

// runRecord runs one `on <sid>` record against s (its ergonomic Query seam), returning the first
// mismatch as an error. Taking the session lets the same logic drive both the sequential map and a
// worker goroutine's handle, and render each result cell in that session's zone. The cursor is always fully drained + closed here (before this returns), so
// any streaming reader-liveness pin is released before the schedule's next step observes the watermark.
func runRecord(s *cSession, sid string, rec cRecord) error {
	switch rec.kind {
	case "statement":
		rows, err := s.execute(rec.sql)
		if err == nil {
			_, err = drainRecord(s.h, rows, 1, "nosort") // drain to surface any deferred error + release the cursor
		}
		switch rec.expect {
		case "ok":
			if err != nil {
				return fmt.Errorf("[%s] statement expected ok, got error %s\n  SQL: %s", sid, err.Error(), rec.sql)
			}
		case "error":
			if err == nil {
				return fmt.Errorf("[%s] statement expected error %s, but it succeeded\n  SQL: %s", sid, rec.code, rec.sql)
			}
			if got := codeOf(err); got != rec.code {
				return fmt.Errorf("[%s] statement expected error %s, got %s\n  SQL: %s", sid, rec.code, got, rec.sql)
			}
		default:
			return fmt.Errorf("[%s] unknown statement kind %q", sid, rec.expect)
		}
	case "query":
		rows, err := s.execute(rec.sql)
		if err != nil {
			return fmt.Errorf("[%s] query failed with %s\n  SQL: %s", sid, err.Error(), rec.sql)
		}
		cols := len(rec.coltypes)
		if cols == 0 {
			cols = 1
		}
		actual, derr := drainRecord(s.h, rows, cols, rec.sortmode)
		if derr != nil {
			return fmt.Errorf("[%s] query failed with %s\n  SQL: %s", sid, derr.Error(), rec.sql)
		}
		expected := applySort(rec.expected, cols, rec.sortmode)
		if !equalColtyped(actual, expected, rec.coltypes, cols) {
			return fmt.Errorf("[%s] query result mismatch\n  SQL: %s\n  expected: %v\n  actual:   %v", sid, rec.sql, expected, actual)
		}
	default:
		return fmt.Errorf("[%s] unknown record kind %q", sid, rec.kind)
	}
	return nil
}

// drainRecord pulls a cursor to exhaustion and returns its rendered+sorted result cells (nil for a
// no-column statement result), always closing the cursor — the concurrency runner's analogue of
// main.go's drainQuery. Cost is not needed here (concurrency schedules assert on rows, not cost). Each
// cell renders through sess, the session that ran the record (renderCells, timezones.md §9.5).
func drainRecord(sess *jed.Session, rows *jed.Rows, cols int, sortmode string) ([]string, error) {
	defer rows.Close()
	hasCols := len(rows.ColumnNames()) > 0
	var values [][]jed.Value
	for rows.Next() {
		values = append(values, append([]jed.Value(nil), rows.Row()...))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flat, err := renderCells(sess, values)
	if err != nil {
		return nil, err
	}
	if !hasCols {
		return nil, nil // a bare statement result (the total-query contract — no output columns)
	}
	return applySort(flat, cols, sortmode), nil
}

// Neither a pinned read nor a regular session takes the writer gate at open.
func openSession(db *jed.Database, mode string) (*cSession, error) {
	if mode == "read" {
		return &cSession{h: jed.ReadSessionForTesting(db), mode: mode}, nil
	}
	h, err := db.Session(jed.SessionOptions{})
	if err != nil {
		return nil, err
	}
	return &cSession{h: h, mode: mode}, nil
}

// endSession commits or rolls back a write session and closes other sessions.
func endSession(kind string, s *cSession) error {
	switch kind {
	case "close":
		if s.mode == "write" {
			return fmt.Errorf("close of a write session (use commit/rollback)")
		}
		_ = s.h.Close()
	case "commit":
		if s.mode != "write" {
			return fmt.Errorf("commit requires a write session (use close)")
		}
		return jed.CommitSessionForTesting(s.h)
	case "rollback":
		if s.mode != "write" {
			return fmt.Errorf("rollback requires a write session (use close)")
		}
		return jed.RollbackSessionForTesting(s.h)
	}
	return nil
}

// --- stepped-sequential mode (the binary's default; defines canonical output) ----------------

// runConcurrencyFile runs one `# format: concurrency` file in the canonical stepped-sequential mode.
func runConcurrencyFile(text string) error {
	steps, err := parseSchedule(text)
	if err != nil {
		return err
	}
	return runScheduleSequential(steps, parseAttaches(text))
}

// runScheduleSequential executes a schedule on a single goroutine: the canonical transcript.
//
// The Layer 2 `blocks` annotation (concurrency-testing.md §5) is modeled here without ever truly
// blocking: a queued writer-open is NOT run when it is seen (calling Write() now would block the
// single goroutine forever on the held gate), but recorded — and run at the gate-releasing step, the
// instant the holder commits/rolls back. That is the equivalent serial order, identical to what a
// threaded run consistent with the schedule must produce. `gateHolder` is the live writer's sid (the
// single-writer gate), and `blockedSid` is the at-most-one writer queued on it.
func runScheduleSequential(steps []cStep, header []string) error {
	db := scheduleDB(header)
	sessions := map[string]*cSession{}
	gateHolder := "" // the live writer holding the single-writer gate, "" if free
	blockedSid := "" // a writer queued on the gate (Layer 2 `blocks`), "" if none
	for _, st := range steps {
		switch st.kind {
		case "open":
			if _, dup := sessions[st.sid]; dup || st.sid == blockedSid {
				return fmt.Errorf("session %q already open", st.sid)
			}
			switch st.mode {
			case "read", "autocommit":
				if st.blocks {
					return fmt.Errorf("open %s: `blocks` is only valid for a write session", st.sid)
				}
				s, err := openSession(db, st.mode)
				if err != nil {
					return err
				}
				sessions[st.sid] = s
			case "write":
				if st.blocks {
					// Layer 2: assert the gate is held, then QUEUE the open — running Write() now
					// would deadlock the single goroutine. It opens at the releasing step below.
					if gateHolder == "" {
						return fmt.Errorf("open %s write blocks: the writer gate is free (nothing to block on)", st.sid)
					}
					if blockedSid != "" {
						return fmt.Errorf("open %s write blocks: writer %q is already blocked (one at a time)", st.sid, blockedSid)
					}
					blockedSid = st.sid
				} else {
					if gateHolder != "" {
						return fmt.Errorf("open %s write: the gate is held by %q — use `blocks`", st.sid, gateHolder)
					}
					sessions[st.sid] = &cSession{h: jed.WriteSessionForTesting(db), mode: "write"}
					gateHolder = st.sid
				}
			default:
				return fmt.Errorf("unknown session mode %q (want read|write|autocommit)", st.mode)
			}
		case "commit", "rollback", "close":
			if st.sid == blockedSid {
				return fmt.Errorf("%s of %q while it is blocked on the writer gate", st.kind, st.sid)
			}
			s, ok := sessions[st.sid]
			if !ok {
				return fmt.Errorf("%s of unknown session %q", st.kind, st.sid)
			}
			if err := endSession(st.kind, s); err != nil {
				return fmt.Errorf("%s %s: %w", st.kind, st.sid, err)
			}
			delete(sessions, st.sid)
			// If the ended session held the gate, release it — and let the queued writer (if any)
			// acquire it now: it opens (Write() no longer blocks) capturing the version just
			// published, the equivalent serial order (§5).
			if st.sid == gateHolder {
				gateHolder = ""
				if blockedSid != "" {
					sessions[blockedSid] = &cSession{h: jed.WriteSessionForTesting(db), mode: "write"}
					gateHolder = blockedSid
					blockedSid = ""
				}
			}
		case "expect":
			got := expectValue(db, st.expectKind)
			if got != st.expectVal {
				return fmt.Errorf("expect %s %d, got %d", st.expectKind, st.expectVal, got)
			}
		case "on":
			if st.sid == blockedSid {
				return fmt.Errorf("on %q while it is blocked on the writer gate", st.sid)
			}
			s, ok := sessions[st.sid]
			if !ok {
				return fmt.Errorf("on unknown session %q", st.sid)
			}
			if s.mode == "autocommit" && gateHolder != "" {
				return fmt.Errorf("autocommit while %q holds the writer gate", gateHolder)
			}
			if err := runRecord(s, st.sid, st.rec); err != nil {
				return err
			}
		}
	}
	if len(sessions) != 0 || blockedSid != "" {
		return fmt.Errorf("file ended with sessions still open: %s", leftoverList(sessions, blockedSid))
	}
	return nil
}

// expectValue reads the Database state a `expect <kind>` directive asserts.
func expectValue(db *jed.Database, kind string) uint64 {
	if kind == "oldest_live" {
		return jed.OldestLiveTxidForTesting(db)
	}
	return db.Version() // "version"
}

// leftoverList joins the still-open session ids (plus the queued-but-blocked writer, if any) in
// sorted order — a deterministic message; map iteration order must never leak (CLAUDE.md §8).
func leftoverList(sessions map[string]*cSession, blockedSid string) string {
	open := make([]string, 0, len(sessions)+1)
	for sid := range sessions {
		open = append(open, sid)
	}
	if blockedSid != "" {
		open = append(open, blockedSid)
	}
	sort.Strings(open)
	return strings.Join(open, ", ")
}

// --- stepped-threaded mode (opt-in, `go test -race`; real concurrent-path coverage) ----------

// cCmd is a command sent from the driver to a session's worker goroutine.
type cCmd struct {
	end  bool    // true → end the session (kind tells how); false → run rec
	kind string  // end: commit | rollback | close
	rec  cRecord // run
}

// cWorker is a spawned per-session worker: its command channel, its reply channel, and a done
// channel closed when the goroutine exits (the join point).
type cWorker struct {
	autocommit bool
	cmd        chan cCmd
	reply      chan error
	done       chan struct{}
}

// sessionWorker runs a pinned reader or a regular session until close.
func sessionWorker(db *jed.Database, sid, mode string, cmd chan cCmd, reply chan error, done chan struct{}) {
	defer close(done)
	s, err := openSession(db, mode)
	reply <- err
	if err != nil {
		return
	}
	for c := range cmd {
		if c.end {
			var err error
			if c.kind == "close" {
				s.h.Close() // deregister BEFORE the reply, so the watermark is advanced on return
			} else {
				err = fmt.Errorf("%s requires a write session (use close)", c.kind)
			}
			reply <- err
			return
		}
		reply <- runRecord(s, sid, c.rec)
	}
	s.h.Close() // teardown: command channel closed without an explicit end
}

// writeWorker is a write session's goroutine: it acquires the writer gate, runs records against the
// working set, and on `commit`/`rollback` (or teardown) ends the transaction, releasing the gate.
func writeWorker(db *jed.Database, sid string, cmd chan cCmd, reply chan error, done chan struct{}) {
	defer close(done)
	s := &cSession{h: jed.WriteSessionForTesting(db), mode: "write"}
	reply <- nil // ack the open: the writer gate is held, the working set captured
	for c := range cmd {
		if c.end {
			var err error
			switch c.kind {
			case "commit":
				err = jed.CommitSessionForTesting(s.h)
			case "rollback":
				err = jed.RollbackSessionForTesting(s.h)
			default:
				err = fmt.Errorf("%s of a write session (use commit/rollback)", c.kind)
			}
			reply <- err
			return
		}
		reply <- runRecord(s, sid, c.rec)
	}
	_ = jed.RollbackSessionForTesting(s.h) // teardown: command channel closed without an explicit end (release gate)
}

// newCWorker mints the channels for a per-session worker goroutine.
func newCWorker() *cWorker {
	return &cWorker{cmd: make(chan cCmd), reply: make(chan error), done: make(chan struct{})}
}

// blockedWorker is a writer-open queued on the held gate (Layer 2 `blocks`): its goroutine is spawned
// and stuck inside Write() on the single-writer gate, so its open ack is NOT yet received. It is
// drained at the gate-releasing step, when its Write() returns and it sends the deferred ack.
type blockedWorker struct {
	sid string
	w   *cWorker
}

// cDriver holds the threaded-mode state: the live (open-acked) workers, the gate holder, and the
// at-most-one writer queued on the gate. Methods drive one step / tear the schedule down.
type cDriver struct {
	db         *jed.Database
	workers    map[string]*cWorker
	gateHolder string         // the live writer holding the single-writer gate, "" if free
	blocked    *blockedWorker // a writer queued on the gate (Layer 2), nil if none
}

// runScheduleThreaded executes a schedule with one goroutine per session, the listed order enforced
// by a turn token: the driver sends a command and waits for the worker's reply (and, for an end
// step, joins the goroutine) before advancing — so exactly one session runs at a time, in order, yet
// every operation runs on a real goroutine against the shared handle (race-detector coverage). The
// canonical result is identical to the sequential mode (concurrency-testing.md §2/§4.3). The Layer 2
// `blocks` annotation additionally drives the REAL blocking acquire: the queued writer's goroutine
// stays parked inside Write() on the held gate (its open ack deferred) until the holder releases it,
// the one concurrency path the sequential walk never exercises (§5).
func runScheduleThreaded(steps []cStep, attaches []string) error {
	d := &cDriver{db: scheduleDB(attaches), workers: map[string]*cWorker{}}
	var result error
	for _, st := range steps {
		if err := d.step(st); err != nil {
			result = err
			break
		}
	}
	open := d.teardown()
	if result == nil && len(open) != 0 {
		return fmt.Errorf("file ended with sessions still open: %s", strings.Join(open, ", "))
	}
	return result
}

// step runs one schedule step in threaded mode (spawn/dispatch to the session's goroutine, queue or
// hand off a blocked writer, or read the Database state for an `expect`).
func (d *cDriver) step(st cStep) error {
	switch st.kind {
	case "open":
		if _, dup := d.workers[st.sid]; dup || (d.blocked != nil && d.blocked.sid == st.sid) {
			return fmt.Errorf("session %q already open", st.sid)
		}
		switch st.mode {
		case "read", "autocommit":
			if st.blocks {
				return fmt.Errorf("open %s: `blocks` is only valid for a write session", st.sid)
			}
			w := newCWorker()
			w.autocommit = st.mode == "autocommit"
			go sessionWorker(d.db, st.sid, st.mode, w.cmd, w.reply, w.done)
			if err := <-w.reply; err != nil { // turn token: wait for the open ack before advancing
				<-w.done
				return fmt.Errorf("open %s: %w", st.sid, err)
			}
			d.workers[st.sid] = w
			return nil
		case "write":
			if st.blocks {
				// Layer 2: validate BEFORE spawning (an unspawned error path leaves nothing parked on
				// the gate to clean up). The gate must be held, and at most one writer may block.
				if d.gateHolder == "" {
					return fmt.Errorf("open %s write blocks: the writer gate is free (nothing to block on)", st.sid)
				}
				if d.blocked != nil {
					return fmt.Errorf("open %s write blocks: writer %q is already blocked (one at a time)", st.sid, d.blocked.sid)
				}
				w := newCWorker()
				go writeWorker(d.db, st.sid, w.cmd, w.reply, w.done)
				// Do NOT receive the ack: the goroutine is parked inside Write() on the held gate. The
				// ack arrives only when the holder releases it (drained at the releasing step).
				d.blocked = &blockedWorker{sid: st.sid, w: w}
				return nil
			}
			if d.gateHolder != "" {
				// A non-blocking write-open on a held gate would park the goroutine in Write() and the
				// turn-token recv below would deadlock the driver — reject it (the schedule wants `blocks`).
				return fmt.Errorf("open %s write: the gate is held by %q — use `blocks`", st.sid, d.gateHolder)
			}
			w := newCWorker()
			go writeWorker(d.db, st.sid, w.cmd, w.reply, w.done)
			if err := <-w.reply; err != nil {
				<-w.done
				return fmt.Errorf("open %s: %w", st.sid, err)
			}
			d.workers[st.sid] = w
			d.gateHolder = st.sid
			return nil
		default:
			return fmt.Errorf("unknown session mode %q (want read|write|autocommit)", st.mode)
		}
	case "on":
		if d.blocked != nil && d.blocked.sid == st.sid {
			return fmt.Errorf("on %q while it is blocked on the writer gate", st.sid)
		}
		w, ok := d.workers[st.sid]
		if !ok {
			return fmt.Errorf("on unknown session %q", st.sid)
		}
		if w.autocommit && d.gateHolder != "" {
			return fmt.Errorf("autocommit while %q holds the writer gate", d.gateHolder)
		}
		w.cmd <- cCmd{rec: st.rec}
		return <-w.reply
	case "commit", "rollback", "close":
		if d.blocked != nil && d.blocked.sid == st.sid {
			return fmt.Errorf("%s of %q while it is blocked on the writer gate", st.kind, st.sid)
		}
		w, ok := d.workers[st.sid]
		if !ok {
			return fmt.Errorf("%s of unknown session %q", st.kind, st.sid)
		}
		releasing := st.sid == d.gateHolder
		if releasing && d.blocked != nil {
			// Layer 2 real-blocking verification (§5): the queued writer must NOT have acquired the
			// gate yet — its open ack must still be pending while the holder still holds the gate.
			select {
			case <-d.blocked.w.reply:
				return fmt.Errorf("blocked writer %q acquired the gate before %q released it", d.blocked.sid, st.sid)
			default:
			}
		}
		w.cmd <- cCmd{end: true, kind: st.kind}
		err := <-w.reply
		<-w.done // join AFTER the reply, so the handle's deregister/gate-release has happened
		delete(d.workers, st.sid)
		if err != nil {
			return fmt.Errorf("%s %s: %w", st.kind, st.sid, err)
		}
		if releasing {
			d.gateHolder = ""
			if d.blocked != nil {
				// The gate is free now: the queued writer's parked Write() returns and the goroutine
				// sends the deferred ack. Receive it (the open logically completes), promoting it to
				// the live gate holder — capturing the version the holder just published (§5).
				b := d.blocked
				d.blocked = nil
				if ackErr := <-b.w.reply; ackErr != nil {
					<-b.w.done
					return fmt.Errorf("open %s: %w", b.sid, ackErr)
				}
				d.workers[b.sid] = b.w
				d.gateHolder = b.sid
			}
		}
		return nil
	case "expect":
		got := expectValue(d.db, st.expectKind)
		if got != st.expectVal {
			return fmt.Errorf("expect %s %d, got %d", st.expectKind, st.expectVal, got)
		}
		return nil
	}
	return fmt.Errorf("unknown concurrency directive %q", st.kind)
}

// teardown ends every still-open worker and returns their ids (sorted, for a deterministic leftover
// message). Live workers go first — closing a command channel ends the loop (a read handle
// deregisters; a write handle rolls back + releases the gate) — so a still-parked blocked writer can
// then unblock: with the gate freed, its Write() returns, it sends the deferred ack (received here to
// unblock the send), and closing its command channel rolls back its empty transaction.
func (d *cDriver) teardown() []string {
	leftover := make([]string, 0, len(d.workers)+1)
	live := make([]string, 0, len(d.workers))
	for sid := range d.workers {
		live = append(live, sid)
	}
	sort.Strings(live) // deterministic order; map iteration order must never leak (CLAUDE.md §8)
	for _, sid := range live {
		w := d.workers[sid]
		close(w.cmd)
		<-w.done
		leftover = append(leftover, sid)
	}
	if d.blocked != nil {
		b := d.blocked
		<-b.w.reply    // the gate is free now → its parked Write() returned; unblock the ack send
		close(b.w.cmd) // end its (empty) transaction → the goroutine rolls back and exits
		<-b.w.done
		leftover = append(leftover, b.sid)
	}
	sort.Strings(leftover)
	return leftover
}
