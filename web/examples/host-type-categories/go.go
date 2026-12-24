package main

import (
	"context"
	"fmt"
	"log"
	"os"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// slug is a URL slug: lowercase ASCII letters, digits and hyphens. It is a string type (category
	// S, as text is), and an implicit cast to text lets it sit beside text in COALESCE, CASE and
	// UNION and fill a built-in function's text argument.
	slug := jed.NewHostType("slug", "example.com/slug",
		func(text string) ([]byte, error) {
			for _, c := range text {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid slug: " + text}
				}
			}
			return []byte(text), nil
		},
		func(body []byte) string { return string(body) },
	).WithCategory('S')
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterType(slug); err != nil {
		log.Fatal(err)
	}
	slugText := jed.NewHostFunction("slug_text", []string{"slug"}, "text", func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		return jed.TextValue(string(args[0].HostBody())), nil
	}).WithVolatility(jed.VolatilityImmutable)
	if err := builder.RegisterFunction(slugText); err != nil {
		log.Fatal(err)
	}
	if err := builder.RegisterCast(jed.NewHostCast("slug", "text", "slug_text", jed.CastImplicit)); err != nil {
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

	if _, err := db.Exec(ctx, "CREATE TABLE project_page (id i64 PRIMARY KEY REFERENCES projects(id), slug slug, title text NOT NULL)"); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO project_page VALUES (1, 'getting-started', 'Getting Started'), (2, NULL, 'Drafts')"); err != nil {
		log.Fatal(err)
	}
	// COALESCE(slug, title) is text: slug is not its category's preferred type and casts implicitly
	// to text, as varchar does in PostgreSQL. length(slug) reads the slug through the same cast.
	rows, err := db.Query(ctx, "SELECT COALESCE(slug, title), length(slug) FROM project_page ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Printf("%s %s\n", r[0], r[1]) // getting-started 15, then Drafts NULL
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
