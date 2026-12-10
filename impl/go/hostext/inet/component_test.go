package inet_test

import (
	"errors"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// TestComponentOwnsItsTypes: inet registers under its own component (jed.EnvironmentBuilder.Component),
// so a registration outside it, or in another component, cannot add a cast or GiST opclass over
// its types (builtin-registration.md D1 item 5): 42501, checked before the pair's or type's
// duplicate.
func TestComponentOwnsItsTypes(t *testing.T) {
	t.Parallel()
	b := jed.NewEnvironmentBuilder()
	if err := inet.Register(b); err != nil {
		t.Fatal(err)
	}
	code := func(err error) string {
		var ee *jed.EngineError
		if !errors.As(err, &ee) {
			return "no error"
		}
		return ee.State.Code()
	}
	cast := jed.NewHostCast("inet", "text", "text", jed.CastExplicit)
	if c := code(b.RegisterCast(cast)); c != "42501" {
		t.Fatalf("default component's cast over inet: %s, want 42501", c)
	}
	if c := code(b.Component("other", func(b *jed.EnvironmentBuilder) error { return b.RegisterCast(cast) })); c != "42501" {
		t.Fatalf("another component's cast over inet: %s, want 42501", c)
	}
	if c := code(b.RegisterGistOpclass("cidr", &jed.HostGistOpclass{})); c != "42501" {
		t.Fatalf("default component's opclass on cidr: %s, want 42501", c)
	}
	// inet's own component, entered again, owns them: the pair's duplicate check applies.
	if c := code(b.Component(inet.ComponentID, func(b *jed.EnvironmentBuilder) error { return b.RegisterCast(cast) })); c != "42710" {
		t.Fatalf("inet's component's cast over inet: %s, want 42710", c)
	}
}
