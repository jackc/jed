package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// ticks counts seconds; its typmod is a unit, so ticks(60) holds whole minutes. typmod_apply cuts a
	// value to the unit, and the typmod input reads text under the typmod as a count of units:
	// '5'::ticks(60) is 300 seconds, where the input followed by typmod_apply would give 0.
	readInt := func(text string) (int64, error) { return strconv.ParseInt(text, 10, 64) }
	ticks := jed.NewHostIntType("ticks", "example.com/ticks", jed.HostInt64, readInt,
		func(v int64) string { return strconv.FormatInt(v, 10) + "s" },
	).WithIntTypmod(
		func(mods []int64) (int32, error) {
			if len(mods) != 1 || mods[0] < 1 || mods[0] > 86400 {
				return 0, &jed.EngineError{State: jed.InvalidParameterValue, Message: "unit for type ticks must be between 1 and 86400"}
			}
			return int32(mods[0]), nil
		},
		func(unit int32) string { return "(" + strconv.Itoa(int(unit)) + ")" },
		func(v int64, unit int32, _ bool) (int64, error) { return v - v%int64(unit), nil },
	).WithIntTypmodInput(func(text string, unit int32) (int64, error) {
		n, err := readInt(text)
		if err != nil {
			return 0, err
		}
		if n > math.MaxInt64/int64(unit) || n < math.MinInt64/int64(unit) {
			return 0, &jed.EngineError{State: jed.NumericValueOutOfRange, Message: "value out of range for type ticks"}
		}
		return n * int64(unit), nil
	})

	// stamp is seconds since the epoch. Its input reads the session: 'N local' is a wall clock in the
	// session time zone and 'now' the transaction clock, so the input is STABLE, as timestamptz's is.
	stamp := jed.NewHostIntType("stamp", "example.com/stamp", jed.HostInt64, nil,
		func(v int64) string { return "@" + strconv.FormatInt(v, 10) },
	).WithIntSessionInput(func(ctx *jed.HostContext, text string) (int64, error) {
		if text == "now" {
			micros, err := ctx.TransactionTime()
			return micros / 1_000_000, err
		}
		num, local := strings.CutSuffix(text, " local")
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil || !local {
			return n, err
		}
		offset, err := ctx.TimeZoneOffset(n * 1_000_000)
		return n - int64(offset), err
	})

	builder := jed.NewEnvironmentBuilder()
	for _, t := range []*jed.HostType{ticks, stamp} {
		if err := builder.RegisterType(t); err != nil {
			log.Fatal(err)
		}
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	seed, err := os.ReadFile("issue-tracker.sql")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.ExecuteScript(ctx, string(seed)); err != nil {
		log.Fatal(err)
	}

	if _, err := db.Exec(ctx, "CREATE TABLE issue_reminder (id i64 PRIMARY KEY REFERENCES issues(id), every ticks(60))"); err != nil {
		log.Fatal(err)
	}
	// A store of text reads it under the column's typmod; a ticks value takes typmod_apply.
	if _, err := db.Exec(ctx, "INSERT INTO issue_reminder VALUES (1, '5'), (2, '125'::ticks)"); err != nil {
		log.Fatal(err)
	}
	show := func(s *jed.Session, sql string) {
		rows, err := s.Query(ctx, sql)
		if err != nil {
			log.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			fmt.Println(rows.Row()[0])
		}
		if err := rows.Err(); err != nil {
			log.Fatal(err)
		}
	}
	s, err := db.Session(jed.SessionOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer s.Close()
	show(s, "SELECT every FROM issue_reminder ORDER BY id") // 300s, 120s

	// The same prepared literal reads the wall clock in each session time zone.
	stmt, err := s.Prepare("SELECT '0 local'::stamp")
	if err != nil {
		log.Fatal(err)
	}
	for _, zone := range []string{"UTC", "-02:00"} {
		if err := s.SetTimeZone(zone); err != nil {
			log.Fatal(err)
		}
		var got string
		if err := s.QueryRowPrepared(ctx, stmt).Scan(&got); err != nil {
			log.Fatal(err)
		}
		fmt.Println(zone, got) // UTC @0, -02:00 @-7200
	}
	// A STABLE input cannot back an index expression (42P17), as timestamptz's cannot.
	_, err = db.Exec(ctx, "CREATE TABLE ev (id i64 PRIMARY KEY REFERENCES issues(id), at stamp, t text)")
	if err != nil {
		log.Fatal(err)
	}
	_, err = db.Exec(ctx, "CREATE INDEX ev_t ON ev ((t::stamp))")
	fmt.Println(err)
}
