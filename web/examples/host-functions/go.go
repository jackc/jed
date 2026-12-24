package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// A host registers its own SCALAR FUNCTIONS over the built-in types on an EnvironmentBuilder,
	// builds the (immutable) Environment, and hands it to Create/Open — every session of the handle
	// shares it. It is never written to the file (a reopening host brings its own).
	builder := jed.NewEnvironmentBuilder()

	// discount(cents, pct) -> the price after a whole-percent discount. STRICT — a NULL argument
	// short-circuits to NULL before the kernel runs, so the closure never sees one — and reached by an
	// EXACT (i64, i64) signature (no implicit promotion; a built-in of the same signature would win).
	// WithCost(2) is charged once per call and gated against a session's MaxCost, so the function stays
	// inside the untrusted-query bound.
	err := builder.RegisterFunction(
		jed.NewHostFunction("discount", []string{"i64", "i64"}, "i64",
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				var cents, pct int64
				if err := args[0].Scan(&cents); err != nil {
					return jed.Value{}, err
				}
				if err := args[1].Scan(&pct); err != nil {
					return jed.Value{}, err
				}
				return jed.IntValue(cents - cents*pct/100), nil
			}).
			WithVolatility(jed.VolatilityImmutable). // same inputs ⇒ same output
			WithCost(2).                             //
			WithTraps(false).                        // never returns an error, so a filter on it may run early
			WithPreservesEquality(true).             // equal inputs ⇒ equal outputs
			WithComponentID("com.example/discount"). // a stable identity for index-backing
			WithSemanticVersion(1))                  // bump when a formula change invalidates keys
	if err != nil {
		log.Fatal(err)
	}

	// with_tax(cents) -> cents plus 8% tax, as a BATCH kernel: it receives a whole column of rows per
	// call (args[0][i] is row i's argument) and appends one result per row to out. jed calls it once
	// per chunk where it already holds the rows, and one row at a time elsewhere — same rows, cost, and
	// errors either way.
	err = builder.RegisterFunction(
		jed.NewHostBatchFunction("with_tax", []string{"i64"}, "i64",
			func(_ *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
				for _, v := range args[0] {
					var cents int64
					if err := v.Scan(&cents); err != nil {
						return out, err // the rows before this one succeeded
					}
					out = append(out, jed.IntValue(cents+cents*8/100))
				}
				return out, nil
			}).
			WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		log.Fatal(err)
	}

	// shout(text) -> the text upper-cased, metering its own work through the call context every
	// kernel receives first: one unit per 64 bytes against the statement's cost ceiling (54P01 past
	// it), and the result's size reserved against max_scalar_bytes (54P04) before it is built.
	err = builder.RegisterFunction(
		jed.NewHostFunction("shout", []string{"text"}, "text",
			func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
				s := args[0].String()
				if err := ctx.Charge(int64(len(s)/64 + 1)); err != nil {
					return jed.Value{}, err
				}
				if err := ctx.ReserveScalar(int64(len(s))); err != nil {
					return jed.Value{}, err
				}
				return jed.TextValue(strings.ToUpper(s)), nil
			}).
			WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		log.Fatal(err)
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

	mustExec(db, "CREATE TABLE issue_service (id i64 PRIMARY KEY REFERENCES issues(id), name text, price_cents i64)")
	mustExec(db, "INSERT INTO issue_service VALUES (1, 'Review', 1250), (2, 'Audit', 400)")

	// Because discount is IMMUTABLE and carries a component identity, it can back a persisted index.
	// On reopen, if the environment supplies a different component/version, the index is skipped for
	// reads (a correct heap scan) and refused for writes — never a silently stale result.
	mustExec(db, "CREATE INDEX sale_price ON issue_service (discount(price_cents, 10))")
	// REINDEX keeps the selected discount overload if a closer match is added.
	mustExec(db, "REINDEX INDEX sale_price")

	// Filter at the indexed 10% discount, then quote a 15% promotion.
	rows, err := db.Query(ctx,
		"SELECT shout(name), discount(price_cents, 15) AS sale, with_tax(price_cents) AS total "+
			"FROM issue_service WHERE discount(price_cents, 10) <= 1200 ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// REVIEW -> 1063 / 1350, AUDIT -> 340 / 432
		fmt.Printf("%s -> %s / %s\n", r[0], r[1], r[2])
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}

func mustExec(db *jed.Database, sql string) {
	if _, err := db.Exec(context.Background(), sql); err != nil {
		log.Fatal(err)
	}
}
