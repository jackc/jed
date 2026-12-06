package inet_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

func env(t *testing.T) *jed.Environment {
	b := jed.NewEnvironmentBuilder()
	if err := inet.Register(b); err != nil {
		t.Fatalf("register: %v", err)
	}
	return b.Build()
}

func run(db *jed.Database, sql string) string {
	rows, err := db.Query(context.Background(), sql)
	if err != nil {
		var ee *jed.EngineError
		if errors.As(err, &ee) {
			s := "ERROR " + ee.State.Code() + ": " + ee.Message
			if ee.Detail != "" {
				s += " DETAIL " + ee.Detail
			}
			return s
		}
		return "ERR " + err.Error()
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cells []string
		for _, v := range rows.Row() {
			if v.IsNull() {
				cells = append(cells, "NULL")
			} else {
				cells = append(cells, v.String())
			}
		}
		out = append(out, strings.Join(cells, "|"))
	}
	if err := rows.Err(); err != nil {
		var ee *jed.EngineError
		if errors.As(err, &ee) {
			return strings.Join(out, "; ") + " ERROR " + ee.State.Code() + ": " + ee.Message
		}
		return "ERR " + err.Error()
	}
	return strings.Join(out, "; ")
}

func TestSmoke(t *testing.T) {
	path := os.Getenv("INET_SMOKE")
	if path == "" {
		t.Skip("set INET_SMOKE to a file of SQL statements")
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: env(t)})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		t.Logf("%s\n    => %s", line, run(db, line))
	}
}
