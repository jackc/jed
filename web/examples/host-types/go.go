package main

import (
	"bytes"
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
	// Support equality and inet_same_family in the type owner's component. Each leaf holds
	// the address body. A subtree keeps the common prefix of its addresses.
	if err := builder.Component(inet.ComponentID, func(b *jed.EnvironmentBuilder) error {
		return b.RegisterNamedGistOpclass("inet", &jed.HostGistOpclass{
			Name:      "gateway_eq_ops",
			Operators: []jed.HostGistOperator{{Symbol: "=", Right: "inet"}},
			PredicateBounds: []jed.HostGistPredicate{{
				Name: "inet_same_family", Args: []string{"inet", "inet"}, IndexedArgs: []int{0, 1},
				Prepare: func(_ int, args []jed.Value) func([]byte) bool {
					family := args[0].HostBody()[0]
					return func(bound []byte) bool { return len(bound) == 0 || bound[0] == family }
				},
			}},
			// Merging a prefix with any address below it keeps that prefix.
			CanonicalUnion: true,
			Union: func(a, b []byte) []byte {
				i := 0
				for i < len(a) && i < len(b) && a[i] == b[i] {
					i++
				}
				return bytes.Clone(a[:i])
			},
			Consistent: func(bound []byte, _ string, query jed.Value) bool {
				return bytes.HasPrefix(query.HostBody(), bound)
			},
		})
	}); err != nil {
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

	// inet_ops is the default. Select the equality class explicitly for gateway.
	mustExec(db, "CREATE INDEX route_net ON route USING gist (net inet_ops)")
	mustExec(db, "CREATE INDEX route_gateway ON route USING gist (gateway gateway_eq_ops)")
	mustExec(db, "CREATE INDEX route_prefix ON route USING gist (masklen(net))")

	// For a table of destinations, probe route_net once per outer row with
	// SELECT d.addr, r.net FROM destinations d LEFT JOIN route r ON d.addr <<= r.net
	// The declared commutator lets the index on the right serve this predicate.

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
