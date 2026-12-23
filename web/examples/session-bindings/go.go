package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

// A function captures its key once and reads the executing session on every call.
func reader(name string, key jed.SessionKey[int64]) *jed.HostFunction {
	return jed.NewHostFunction(name, nil, "i64",
		func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			n, ok, err := key.Get(ctx)
			if err != nil || !ok {
				return jed.NullValue(), err
			}
			return jed.IntValue(n), nil
		}).WithVolatility(jed.VolatilityStable)
}

func main() {
	tenant := jed.NewSessionKey[int64]()
	days := jed.NewSessionKeyWithInitializer(func() int64 { return 30 })
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterFunction(reader("current_tenant_id", tenant)); err != nil {
		log.Fatal(err)
	}
	if err := builder.RegisterFunction(reader("retention_days", days)); err != nil {
		log.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	stmt, err := db.Prepare("SELECT current_tenant_id(), retention_days(), timestamptz '2024-01-15 12:00:00+00'")
	if err != nil {
		log.Fatal(err)
	}
	for _, bindings := range [][]jed.SessionBinding{
		{tenant.Bind(42)},               // first read initializes 30 days
		{tenant.Bind(7), days.Bind(90)}, // skips the initializer
	} {
		s, err := db.Session(jed.SessionOptions{Bindings: bindings, TimeZone: "+05:00"})
		if err != nil {
			log.Fatal(err)
		}
		var id, keep int64
		var at jed.Value
		if err := s.QueryRowPrepared(context.Background(), stmt).Scan(&id, &keep, &at); err != nil {
			log.Fatal(err)
		}
		text, err := s.Render(at)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("tenant %d, keep %d days at %s\n", id, keep, text)
		s.Close()
	}
}
