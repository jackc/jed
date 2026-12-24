package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// This illustrative distance counts mismatched bytes in the encoded addresses.
// Only the known prefix can contribute to a subtree's lower bound.
func prefixDifferences(prefix, query []byte) int {
	n := 0
	for i, b := range prefix {
		if i >= len(query) || query[i] != b {
			n++
		}
	}
	return n
}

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
	// Register distance, equality and inet_same_family in the type owner's component.
	// Each leaf holds the address body. A subtree keeps the common prefix of its addresses.
	if err := builder.Component(inet.ComponentID, func(b *jed.EnvironmentBuilder) error {
		family := jed.NewHostOperator("~", "inet_same_family", "inet", "inet").WithCommutator("~")
		if err := b.RegisterOperator(family); err != nil {
			return err
		}
		// Keep addresses in the gateway's family. The first byte identifies IPv4 or IPv6.
		peers := jed.NewHostFunction("gateway_peers", []string{"inet", "inet[]"}, "inet[]",
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				family := args[0].HostBody()[0]
				var candidates jed.ArrayVal
				if err := args[1].Scan(&candidates); err != nil {
					return jed.Value{}, err
				}
				var matches []jed.Value
				for _, addr := range candidates.Elements {
					if !addr.IsNull() && addr.HostBody()[0] == family {
						matches = append(matches, addr)
					}
				}
				return jed.ArrayValue(matches), nil
			}).WithVolatility(jed.VolatilityImmutable)
		if err := b.RegisterFunction(peers); err != nil {
			return err
		}
		if err := b.RegisterOperator(jed.NewHostOperator("->", "gateway_peers", "inet", "inet[]")); err != nil {
			return err
		}
		distance := jed.NewHostFunction("gateway_distance", []string{"inet", "inet"}, "f64",
			func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
				a, q := args[0].HostBody(), args[1].HostBody()
				n := prefixDifferences(a, q) + max(0, len(q)-len(a))
				return jed.Float64Value(float64(n)), nil
			}).WithStrict(true).WithVolatility(jed.VolatilityImmutable).WithTraps(false)
		if err := b.RegisterFunction(distance); err != nil {
			return err
		}
		op := jed.NewHostOperator("<->", "gateway_distance", "inet", "inet").WithCommutator("<->")
		if err := b.RegisterOperator(op); err != nil {
			return err
		}
		return b.RegisterNamedGistOpclass("inet", &jed.HostGistOpclass{
			Name:      "gateway_eq_ops",
			Operators: []jed.HostGistOperator{{Symbol: "=", Right: "inet"}},
			Ordering: []jed.HostGistOrder{{
				Symbol: "<->", Right: "inet",
				Prepare: func(query jed.Value) func([]byte) float64 {
					q := query.HostBody()
					return func(bound []byte) float64 { return float64(prefixDifferences(bound, q)) }
				},
			}},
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
	seed, err := os.ReadFile("issue-tracker.sql")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.ExecuteScript(ctx, string(seed)); err != nil {
		log.Fatal(err)
	}

	mustExec(db, "CREATE TABLE team_route (id i64 PRIMARY KEY REFERENCES teams(id), net cidr NOT NULL, gateway inet)")
	mustExec(db, `INSERT INTO team_route VALUES
		(1, '10.0.0.0/8', '10.0.0.1'),
		(2, '10.1.0.0/16', '10.1.0.1'),
		(3, '10.1.2.0/24', '10.1.2.1'),
		(4, '0.0.0.0/0', '192.168.0.1')`)

	// inet_ops is the default. Select the equality class explicitly for gateway.
	mustExec(db, "CREATE INDEX route_net ON team_route USING gist (net inet_ops)")
	mustExec(db, "CREATE INDEX route_gateway ON team_route USING gist (gateway gateway_eq_ops)")
	mustExec(db, "CREATE INDEX route_prefix ON team_route USING gist (masklen(net))")

	// A clean report can still list indexes that the host could not check.
	report, err := db.IntegrityCheck(ctx, "main", jed.IntegrityCheckOptions{})
	if err != nil {
		log.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		log.Fatalf("integrity check: %+v", report)
	}

	// The -> result is an inet[] so we can take the first matching address.
	var peer string
	sql := "SELECT host((gateway -> '{::1,NULL,10.1.0.1}'::inet[])[1]) AS peer FROM team_route WHERE id = 1"
	if err := db.QueryRow(ctx, sql).Scan(&peer); err != nil {
		log.Fatal(err)
	}
	fmt.Println(peer) // 10.1.0.1

	// GiST checks the exact distance before returning the nearest gateway.
	var nearest int32
	sql = "SELECT id FROM team_route ORDER BY gateway <-> '10.1.0.1'::inet, id LIMIT 1"
	if err := db.QueryRow(ctx, sql).Scan(&nearest); err != nil {
		log.Fatal(err)
	}
	fmt.Println(nearest) // 2

	// For a table of destinations, probe route_net once per outer row with
	// SELECT d.addr, r.net FROM destinations d LEFT JOIN team_route r ON d.addr <<= r.net
	// The declared commutator lets the index on the right serve this predicate.

	// Longest-prefix match: the routes whose network contains the address, most specific first.
	// `net >>= $1` is a host operator; the index bounds the scan.
	rows, err := db.Query(ctx,
		"SELECT net, gateway FROM team_route WHERE net >>= $1 ORDER BY masklen(net) DESC", "10.1.2.77")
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
