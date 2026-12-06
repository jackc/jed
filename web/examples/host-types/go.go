package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

func main() {
	// inet.Register adds PostgreSQL's inet and cidr as HOST TYPES: each is a text input and output
	// registered on the EnvironmentBuilder, plus functions (masklen, network, ...), casts, operator
	// overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only the public
	// host-type API (RegisterType, RegisterFunction, RegisterCast, RegisterOperator,
	// RegisterGistOpclass), so it doubles as a template for your own types.
	builder := jed.NewEnvironmentBuilder()
	if err := inet.Register(builder); err != nil {
		log.Fatal(err)
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	mustExec(db, "CREATE TABLE route (id i32 PRIMARY KEY, net cidr NOT NULL, gateway inet)")
	mustExec(db, `INSERT INTO route VALUES
		(1, '10.0.0.0/8', '10.0.0.1'),
		(2, '10.1.0.0/16', '10.1.0.1'),
		(3, '10.1.2.0/24', '10.1.2.1'),
		(4, '0.0.0.0/0', '192.168.0.1')`)

	// A GiST index over the host type: the opclass name is optional in jed (inet_ops is the type's
	// registered opclass) and accepted for PostgreSQL compatibility.
	mustExec(db, "CREATE INDEX route_net ON route USING gist (net inet_ops)")

	// Longest-prefix match: the routes whose network contains the address, most specific first.
	// `net >>= $1` is a host operator; the index bounds the scan.
	rows, err := db.Query(ctx,
		"SELECT net, gateway FROM route WHERE net >>= $1 ORDER BY masklen(net) DESC", "10.1.2.77")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// 10.1.2.0/24 via 10.1.2.1, 10.1.0.0/16 via 10.1.0.1, 10.0.0.0/8 via 10.0.0.1, 0.0.0.0/0 via 192.168.0.1
		fmt.Printf("%s via %s\n", r[0], r[1])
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
