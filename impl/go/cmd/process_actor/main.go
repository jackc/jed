//go:build jedtooling

// Command process_actor is the test-only line actor for the shared real-process corpus.
package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	if err := run(); err != nil {
		replyError(err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 3 {
		return fmt.Errorf("usage: process_actor create|open PATH")
	}
	// Positional arguments after the path: the open timeout, then the page-service owner's
	// idle-in-transaction timeout (spec/design/page-service.md §11.1). key=value arguments set the
	// handoff options (spec/pageservice/README.md §6.5): ownership=prefer|yield|never, yield_grace,
	// shutdown_grace, idle_session (milliseconds), max_connections; synchronous=off batches the handle's
	// barriers (spec/design/validated-cow.md §4).
	timeout := 5 * time.Second
	var idle *time.Duration
	var positional []string
	options := map[string]string{}
	for _, arg := range os.Args[3:] {
		if key, value, ok := strings.Cut(arg, "="); ok {
			options[key] = value
		} else {
			positional = append(positional, arg)
		}
	}
	if len(positional) > 0 {
		timeout, _ = time.ParseDuration(positional[0] + "ms")
	}
	if len(positional) > 1 {
		ms, _ := time.ParseDuration(positional[1] + "ms")
		idle = &ms
	}
	millis := func(key string) *time.Duration {
		value, ok := options[key]
		if !ok {
			return nil
		}
		ms, _ := time.ParseDuration(value + "ms")
		return &ms
	}
	ownership := jed.OwnershipPrefer
	switch options["ownership"] {
	case "yield":
		ownership = jed.OwnershipYield
	case "never":
		ownership = jed.OwnershipNever
	}
	maxConnections, _ := strconv.Atoi(options["max_connections"])
	synchronous := jed.SynchronousOn
	if options["synchronous"] == "off" {
		synchronous = jed.SynchronousOff
	}
	// key=<64 hex digits>: the host key of an encrypted database (spec/design/encryption.md §8).
	var credential *jed.Credential
	if key, ok := options["key"]; ok {
		credential = hostKey(key)
	}
	var db *jed.Database
	var err error
	if os.Args[1] == "owner-idle" {
		// The corpus-through-a-client driver (spec/pageservice/README.md §7): open and close databases
		// as their page-service owner on command.
		return ownerIdle(os.Args[2])
	}
	// create/open use the default locking (the page service); open-exclusive is a non-serving owner.
	locking := jed.LockingAuto
	if os.Args[1] == "open-exclusive" {
		locking = jed.LockingExclusive
	}
	readOnly := os.Args[1] == "open-read-only"
	if os.Args[1] == "open-remote" || os.Args[1] == "open-remote-read-only" {
		// A page client over the stream transport. Go has no serving end, so the transport command is
		// the Rust actor serving PATH (`pages`, named by JED_PAGES_ACTOR): what `jed ssh://host/path`
		// runs, without SSH.
		server := os.Getenv("JED_PAGES_ACTOR")
		if server == "" {
			return fmt.Errorf("open-remote needs JED_PAGES_ACTOR, the Rust process actor")
		}
		serve := "pages"
		if os.Args[1] == "open-remote-read-only" {
			serve = "pages-read-only"
		}
		if options["read_ahead"] == "off" {
			jed.SetPageClientReadAheadForTesting(false)
		}
		transport := []string{server, serve, os.Args[2]}
		if latency, ok := options["latency_us"]; ok {
			transport = append(transport, latency)
		}
		db, err = jed.OpenRemote(transport, "remote:"+os.Args[2], jed.OpenOptions{FileLockTimeout: &timeout, Credential: credential})
	} else if os.Args[1] == "create" {
		db, err = jed.Create(os.Args[2], jed.CreateOptions{Open: jed.OpenOptions{
			Locking: locking, FileLockTimeout: &timeout, IdleInTransactionTimeout: idle,
			IdleSessionTimeout: millis("idle_session"), YieldGrace: millis("yield_grace"), ShutdownGrace: millis("shutdown_grace"), MaxConnections: maxConnections, Ownership: ownership,
			Credential: credential, Synchronous: synchronous,
		}})
	} else {
		db, err = jed.Open(os.Args[2], jed.OpenOptions{
			Locking: locking, FileLockTimeout: &timeout, IdleInTransactionTimeout: idle, ReadOnly: readOnly,
			IdleSessionTimeout: millis("idle_session"), YieldGrace: millis("yield_grace"), ShutdownGrace: millis("shutdown_grace"), MaxConnections: maxConnections, Ownership: ownership,
			Credential: credential, Synchronous: synchronous,
		})
	}
	if err != nil {
		return err
	}
	defer db.Close()
	fmt.Println("READY")

	var reader *jed.Session
	var writer *jed.Session
	// The commit events a COMMIT_HOOK hook recorded, cleared by COMMIT_EVENTS.
	var eventsMu sync.Mutex
	var events []string
	scanner := bufio.NewScanner(os.Stdin)
	// A command line carries hex-encoded SQL, which may exceed bufio's 64 KiB default token.
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	for scanner.Scan() {
		command, argument, _ := strings.Cut(scanner.Text(), "\t")
		var value string
		switch command {
		case "EXEC":
			_, err = db.Exec(context.Background(), sql(argument))
		case "ATTACH":
			parts := strings.SplitN(argument, "\t", 3)
			err = db.Attach(context.Background(), parts[0], jed.AttachFile(parts[2], jed.AttachFileOptions{}), jed.AttachOptions{ReadOnly: parts[1] == "1"})
		case "DETACH":
			err = db.Detach(argument)
		case "QUERY_I64":
			value, err = queryI64(db, sql(argument))
		case "READ_OPEN":
			reader = jed.ReadSessionForTesting(db)
		case "READ_QUERY_I64":
			value, err = queryI64(reader, sql(argument))
		case "READ_CLOSE":
			if reader != nil {
				reader.Close()
				reader = nil
			}
		case "WRITE_OPEN":
			var timeout time.Duration
			if argument != "" {
				timeout, err = time.ParseDuration(argument + "ms")
			}
			if err == nil {
				writer, err = db.Session(jed.SessionOptions{LockTimeout: timeout})
			}
			if err == nil {
				_, err = writer.Begin(context.Background(), jed.TxOptions{})
			}
		case "WRITE_EXEC":
			_, err = writer.Exec(context.Background(), sql(argument))
		case "WRITE_COMMIT":
			err = jed.CommitSessionForTesting(writer)
		case "WRITE_ROLLBACK":
			err = jed.RollbackSessionForTesting(writer)
		case "COMPACT":
			name := argument
			if name == "" {
				name = "main"
			}
			err = db.Compact(context.Background(), name)
		case "BACKUP":
			// The host backup (spec/design/api.md §2.10): BACKUP <form>\t<dest>.
			name, dest, _ := strings.Cut(argument, "\t")
			form := jed.BackupCompacted
			if name == "page_identical" {
				form = jed.BackupPageIdentical
			}
			err = db.Backup(context.Background(), dest, form)
		case "CHANGE_KEY":
			// An encrypted database's credential change and rekey (spec/design/encryption.md §5):
			// CHANGE_KEY <hex>, REKEY <hex> (empty: decrypt).
			err = db.ChangeCredential(context.Background(), "main", hostKey(argument), jed.Argon2Params{})
		case "REKEY":
			var target *jed.Credential
			if argument != "" {
				target = hostKey(argument)
			}
			err = db.Rekey(context.Background(), "main", target, jed.Argon2Params{})
		case "MAX_STORAGE_BYTES":
			bytes, parseErr := strconv.ParseInt(argument, 10, 64)
			if parseErr != nil {
				panic("MAX_STORAGE_BYTES bytes: " + parseErr.Error())
			}
			if bytes <= 0 {
				bytes = jed.Unlimited // the spec's "no limit"
			}
			err = db.SetMaxStorageBytes("main", bytes)
		case "STORAGE_BYTES":
			var bytes int64
			bytes, err = db.StorageBytes("main")
			value = strconv.FormatInt(bytes, 10)
		case "TIME_LOOKUPS", "TIME_SCAN", "TIME_COMMITS":
			// The page-service benchmark's timed loops (spec/design/benchmarks.md §12).
			value, err = timed(db, command, argument)
		case "HANGUP_NEXT_ACK":
			// The commit-resolution test hook (spec/pageservice/README.md §6.4).
			jed.HangUpNextPageServiceAckForTesting(db)
		case "CRASH_NEXT_ACK":
			// Exit instead of acknowledging the next client commit (spec/pageservice/README.md §6.5).
			jed.CrashBeforeNextPageServiceAckForTesting(db)
		case "ROLE":
			// The page-service role test hook (spec/pageservice/README.md §6.5): main's, or an
			// attachment's when the step names one.
			if argument == "" {
				value = jed.PageServiceRoleForTesting(db)
			} else {
				value = jed.PageServiceAttachmentRoleForTesting(db, argument)
			}
		case "TXID":
			value = strconv.FormatUint(db.Version(), 10)
		// Change notifications (spec/design/change-notifications.md): DATA_VERSION [database],
		// COMMIT_HOOK installs a recording hook, COMMIT_EVENTS returns and clears its events.
		case "DATA_VERSION":
			name := argument
			if name == "" {
				name = "main"
			}
			var v uint64
			v, err = db.DataVersion(name)
			value = strconv.FormatUint(v, 10)
		// Durable acknowledgement (spec/design/api.md §2.11): DURABLE_VERSION [database],
		// FLUSH [database], and EXEC_LOCAL <sql>, one autocommit statement on a session whose
		// commit durability is local.
		case "DURABLE_VERSION":
			name := argument
			if name == "" {
				name = "main"
			}
			var v uint64
			v, err = db.DurableVersion(name)
			value = strconv.FormatUint(v, 10)
		case "FLUSH":
			name := argument
			if name == "" {
				name = "main"
			}
			err = db.Flush(context.Background(), name)
		case "EXEC_LOCAL":
			var local *jed.Session
			local, err = db.Session(jed.SessionOptions{CommitDurability: jed.CommitLocal})
			if err == nil {
				_, err = local.Exec(context.Background(), sql(argument))
				local.Close()
			}
		case "COMMIT_HOOK":
			db.SetCommitHook(func(e jed.CommitEvent) {
				eventsMu.Lock()
				events = append(events, renderEvent(e))
				eventsMu.Unlock()
			})
		case "COMMIT_EVENTS":
			eventsMu.Lock()
			value = strings.Join(events, "; ")
			events = nil
			eventsMu.Unlock()
		// COMMIT_EVENTS_WAIT n: as COMMIT_EVENTS once at least n events arrived (at most 10 s): the
		// events another process's commit sends arrive on a delivery goroutine.
		case "COMMIT_EVENTS_WAIT":
			want, parseErr := strconv.Atoi(argument)
			if parseErr != nil {
				panic("COMMIT_EVENTS_WAIT count: " + parseErr.Error())
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				eventsMu.Lock()
				n := len(events)
				eventsMu.Unlock()
				if n >= want || !time.Now().Before(deadline) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			eventsMu.Lock()
			value = strings.Join(events, "; ")
			events = nil
			eventsMu.Unlock()
		case "PAGE_COUNT":
			value = strconv.FormatUint(uint64(jed.PageCountForTesting(db)), 10)
		case "CLOSE":
			if reader != nil {
				reader.Close()
			}
			if writer != nil {
				writer.Close()
			}
			replyOK("")
			return db.Close()
		default:
			panic("unknown actor command " + command)
		}
		if err != nil {
			replyError(err)
			err = nil
		} else {
			replyOK(value)
		}
	}
	return scanner.Err()
}

type queryer interface {
	Query(context.Context, string, ...any) (*jed.Rows, error)
}

func queryI64(handle queryer, query string) (string, error) {
	rows, err := handle.Query(context.Background(), query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return "", err
		}
		fields := make([]string, len(values))
		for i, value := range values {
			fields[i] = fmt.Sprint(value)
		}
		out = append(out, strings.Join(fields, ":"))
	}
	return strings.Join(out, ","), rows.Err()
}

func sql(value string) string {
	bytes, err := hex.DecodeString(value)
	if err != nil {
		panic("command SQL is not hex")
	}
	return string(bytes)
}

func replyOK(value string) {
	fmt.Printf("OK\t%s\n", value)
}

func replyError(err error) {
	var engine *jed.EngineError
	if errors.As(err, &engine) {
		fmt.Printf("ERR\t%s\t%s\n", engine.Code(), hex.EncodeToString([]byte(engine.Message)))
	} else {
		fmt.Printf("ERR\tXXXXX\t%s\n", hex.EncodeToString([]byte(err.Error())))
	}
}

// ownerIdle serves OWNER_OPEN <hex path> / OWNER_CLOSE / CLOSE: it owns one database at a time under
// the page service, so another core's conformance harness can run queries as its client.
// root is the repository root, whose spec bundles the owner loads.
func ownerIdle(root string) error {
	env, err := ownerEnvironment(root)
	if err != nil {
		return err
	}
	fmt.Println("READY")
	var db *jed.Database
	scanner := bufio.NewScanner(os.Stdin)
	// A command line carries hex-encoded SQL, which may exceed bufio's 64 KiB default token.
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	for scanner.Scan() {
		command, argument, _ := strings.Cut(scanner.Text(), "\t")
		var err error
		switch command {
		case "OWNER_OPEN":
			timeout := 5 * time.Second
			db, err = jed.Open(sql(argument), jed.OpenOptions{Locking: jed.LockingAuto, SkipFsync: true, FileLockTimeout: &timeout, Environment: env})
		case "OWNER_CLOSE":
			if db != nil {
				err = db.Close()
				db = nil
			}
		case "CLOSE":
			if db != nil {
				_ = db.Close()
			}
			replyOK("")
			return nil
		default:
			panic("unknown owner-idle command " + command)
		}
		if err != nil {
			replyError(err)
		} else {
			replyOK("")
		}
	}
	return scanner.Err()
}

// ownerEnvironment loads the spec's Unicode and time-zone bundles: like any opener, an owner must
// resolve the collations a file's catalog references (XX002 otherwise), and the corpus files use these.
func ownerEnvironment(root string) (*jed.Environment, error) {
	b := jed.NewEnvironmentBuilder()
	unicode, err := os.ReadFile(filepath.Join(root, "spec", "collation", "fixtures", "unicode.jucd"))
	if err != nil {
		return nil, err
	}
	if err := b.LoadUnicodeData(unicode); err != nil {
		return nil, err
	}
	tz, err := os.ReadFile(filepath.Join(root, "spec", "tz", "fixtures", "tzdata.jtz"))
	if err != nil {
		return nil, err
	}
	if err := b.LoadTimeZoneData(tz); err != nil {
		return nil, err
	}
	return b.Build(), nil
}

// timed runs one of the page-service benchmark's loops (spec/design/benchmarks.md §12) and returns
// "<elapsed ns>:<checksum>". argument is "<iterations>[\t<rows>]". Probe k reads id
// (k * 7919) mod rows + 1, so every core runs the same workload; the checksum is the sum of the
// values read (TIME_LOOKUPS), the last scan's sum (TIME_SCAN), or 0 (TIME_COMMITS).
// renderEvent renders a commit event as the process corpus spells it: `database txid tables[ schema]`,
// the tables comma-separated, `-` for none, `?` for unknown (spec/design/change-notifications.md §2).
func renderEvent(e jed.CommitEvent) string {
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

func timed(db *jed.Database, command, argument string) (string, error) {
	fields := strings.Split(argument, "\t")
	n, _ := strconv.ParseInt(fields[0], 10, 64)
	rows := int64(1)
	if len(fields) > 1 {
		rows, _ = strconv.ParseInt(fields[1], 10, 64)
	}
	ctx := context.Background()
	var checksum int64
	start := time.Now()
	switch command {
	case "TIME_LOOKUPS":
		stmt, err := db.Prepare("SELECT v FROM bench_ps WHERE id = $1")
		if err != nil {
			return "", err
		}
		for k := int64(0); k < n; k++ {
			var v int64
			if err := db.QueryRowPrepared(ctx, stmt, k*7919%rows+1).Scan(&v); err != nil {
				return "", err
			}
			checksum += v
		}
	case "TIME_SCAN":
		for k := int64(0); k < n; k++ {
			if err := db.QueryRow(ctx, "SELECT sum(v)::i64 FROM bench_ps").Scan(&checksum); err != nil {
				return "", err
			}
		}
	case "TIME_COMMITS":
		stmt, err := db.Prepare("UPDATE bench_ps SET v = v + 1 WHERE id = $1")
		if err != nil {
			return "", err
		}
		for k := int64(0); k < n; k++ {
			if _, err := db.ExecPrepared(ctx, stmt, k*7919%rows+1); err != nil {
				return "", err
			}
		}
	}
	return fmt.Sprintf("%d:%d", time.Since(start).Nanoseconds(), checksum), nil
}

// hostKey is a 32-byte host-key credential from 64 hex digits.
func hostKey(text string) *jed.Credential {
	b, err := hex.DecodeString(text)
	if err != nil || len(b) != 32 {
		panic("a 64-hex-digit key")
	}
	var key [32]byte
	copy(key[:], b)
	return jed.KeyCredential(key)
}
