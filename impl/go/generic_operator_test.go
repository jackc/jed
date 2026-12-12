package jed_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// The exact error text of generic and prefix operators (spec/design/grammar.md §4) and of operator
// registration (extensibility.md §4.2.2), which must be byte-identical across cores (CLAUDE.md §8;
// the corpus checks only SQLSTATEs). Mirrors generic_operator_messages (Rust) and "generic operator
// messages" (TS): the statements and wanted lines are the same in all three.
var genericOperatorMessageCases = []struct{ sql, want string }{
	{"SELECT 1 <-> 2", "ERROR 42883: operator does not exist: i32 <-> i32"},
	{"SELECT 'a' <-> 'b'", `ERROR 22P02: invalid input syntax for type ord64: "a"`},
	{"SELECT NULL <-> 1.5", "ERROR 42883: operator does not exist: unknown <-> decimal"},
	{"SELECT '#1'::ord64 <-> 1", "ERROR 42883: operator does not exist: ord64 <-> i32"},
	{"SELECT 2 ^ 3", "ERROR 42883: operator does not exist: i32 ^ i32"},
	{"SELECT @ 1", "ERROR 42883: operator does not exist: @ i32"},
	{"SELECT <-> '#1'::ord64", "ERROR 42883: operator does not exist: <-> ord64"},
	{"SELECT || 'x'", "ERROR 42883: operator does not exist: || text"},
	{"SELECT ~ 'x'::text", "ERROR 42883: operator does not exist: ~ text"},
	{"SELECT 1 */ 2", "ERROR 42883: operator does not exist: i32 */ i32"},
	{"SELECT ^ 1", "ERROR 42601: expected an expression"},
	{"SELECT 1 " + strings.Repeat("@", 64) + " 2", `ERROR 42601: operator too long at or near "` + strings.Repeat("@", 64) + `"`},
}

var registerOperatorMessageCases = []struct{ sym, want string }{
	{"a", `ERROR 42601: "a" is not an operator`},
	{"=>", `ERROR 42601: "=>" is not an operator`},
	{"=", "ERROR 0A000: operator = cannot be overloaded"},
	{"~", "ERROR 42P13: the infix ~ predicate must return boolean"},
	{"~~", "ERROR 42P13: the infix ~~ predicate must return boolean"},
}

func engineMessage(err error) string {
	var ee *jed.EngineError
	if errors.As(err, &ee) {
		return "ERROR " + ee.State.Code() + ": " + ee.Message
	}
	if err == nil {
		return ""
	}
	return "?" + err.Error()
}

func TestGenericOperatorMessages(t *testing.T) {
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range genericOperatorMessageCases {
		rows, err := db.Query(context.Background(), c.sql)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if got := engineMessage(err); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.sql, got, c.want)
		}
	}
	for _, c := range registerOperatorMessageCases {
		b := jed.NewEnvironmentBuilder()
		if err := layouts.Register(b); err != nil {
			t.Fatal(err)
		}
		if got := engineMessage(b.RegisterOperator(jed.NewHostOperator(c.sym, "ord_distance", "ord64", "ord64"))); got != c.want {
			t.Errorf("RegisterOperator(%q)\n got: %s\nwant: %s", c.sym, got, c.want)
		}
	}
}
