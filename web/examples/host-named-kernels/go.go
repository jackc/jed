package main

import (
	"context"
	"fmt"
	"log"
	"os"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// myapp.status_label: a kernel over an enum with exactly these labels. SQL binds it to a
	// database's enum type with CREATE FUNCTION; an enum with other labels is refused (22023).
	label := jed.NewKernel("myapp.status_label",
		[]jed.KernelSlot{jed.KernelEnum("new", "paid", "shipped")}, jed.KernelType("text"),
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			return jed.TextValue("order is " + args[0].String()), nil
		}).
		WithVolatility(jed.VolatilityImmutable).
		WithTraps(false).
		WithVersion(1)
	if err := builder.RegisterKernel(label); err != nil {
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

	for _, sql := range []string{
		// A migration creates the type and the functions over it; both are stored in the file.
		"CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped')",
		"CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label' IMMUTABLE",
		// One of jed's own kernels, with a defaulted parameter.
		// Choose the default before using bump in a stored expression such as an index.
		"CREATE FUNCTION bump(n i64, by i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'",
		"CREATE FUNCTION bump(n i32, by i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'",
		"CREATE TABLE issue_orders (id i64 PRIMARY KEY REFERENCES issues(id), status order_status)",
		// The view calls bump(i64, i64), so dropping the i32 overload is safe.
		"CREATE VIEW order_bumps AS SELECT id, bump(id) AS next_id, status FROM issue_orders",
		"DROP FUNCTION bump(i32, i32)",
		"INSERT INTO issue_orders VALUES (1, 'paid'), (2, 'new')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			log.Fatal(err)
		}
	}
	rows, err := db.Query(ctx, "SELECT next_id, bump(id, by => 10), status_label(status) FROM order_bumps ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], "|", r[1], "|", r[2])
		// 2 | 11 | order is paid
		// 3 | 12 | order is new
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
