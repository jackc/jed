package jed

import (
	"slices"
	"testing"
)

// The built-in types as registrations and the type codecs (builtin-registration.md §3.6 items 1–3,
// D6): what the corpus (types/host_codec_jed.test) cannot express — the binders against the shared
// catalog, the registration's rejections, the public enumeration, and that every environment
// registers the same process-wide entries in the role-first order.

// Every codec row is bound, and every built-in type's entry takes its codec's code.
func TestEngineCodecsBound(t *testing.T) {
	t.Parallel()
	for _, c := range engineCodecs {
		if !c.bound() {
			t.Errorf("codec %s has no binder", c.row.name)
		}
		// The row's session_input is a zone input: the codec reads the session's time zone.
		if c.row.sessionInput != (c.zoneInput != nil) {
			t.Errorf("codec %s: session_input %v, zone input bound %v", c.row.name, c.row.sessionInput, c.zoneInput != nil)
		}
	}
	for _, ty := range builtinTypes {
		c := engineCodecNamed(ty.codec)
		if c == nil || c.row.builtin != ty.name {
			t.Fatalf("built-in type %s names codec %q, which is not its own", ty.name, ty.codec)
		}
		if ty.interned == nil || ty.interned.name != ty.name || !ty.interned.preloaded() {
			t.Fatalf("built-in type %s has no process-wide entry", ty.name)
		}
		if c.row.class != ty.class || int(c.row.param) != ty.width {
			t.Errorf("codec %s's class differs from type %s's", c.row.name, ty.name)
		}
	}
}

// EngineCodecs lists exactly the codecs a host may name, in catalog order.
func TestEngineCodecsEnumeration(t *testing.T) {
	t.Parallel()
	want := []string{
		"int16_io", "int32_io", "int64_io", "bool_io", "decimal_io", "bytea_io", "uuid_io", "timestamp_io",
		"timestamptz_io", "interval_io", "float32_io", "float64_io", "date_io", "time_io", "jsonb_io",
	}
	if got := EngineCodecs(); !slices.Equal(got, want) {
		t.Fatalf("EngineCodecs() = %v, want %v", got, want)
	}
}

// registerBuiltins registers the role types first, then the others, each in scalars.toml order, and
// every builder (and every Environment it builds) holds the same process-wide entries.
func TestBuiltinTypesRegisteredRoleFirst(t *testing.T) {
	t.Parallel()
	b1, b2 := NewEnvironmentBuilder(), NewEnvironmentBuilder()
	if len(b1.types) != len(builtinTypes) {
		t.Fatalf("a new builder holds %d types, want the %d built-ins", len(b1.types), len(builtinTypes))
	}
	var names []string
	for i, e := range b1.types {
		if e != b2.types[i] {
			t.Fatalf("built-in %s is not one process-wide entry", e.name)
		}
		names = append(names, e.name)
	}
	want := []string{
		"i16", "i32", "i64", "boolean", "text", "bpchar", "decimal", "f32", "f64",
		"bytea", "uuid", "timestamp", "timestamptz", "interval", "date", "time", "json", "jsonb", "jsonpath",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("registration order %v, want %v", names, want)
	}
	env := b1.Build()
	if !slices.Equal(env.hosts.builtins, b1.types) || len(env.hosts.types) != 0 {
		t.Fatalf("Build copied or misplaced the built-in entries")
	}
	again := env.ToBuilder().Build()
	if !slices.Equal(again.hosts.builtins, b1.types) {
		t.Fatalf("ToBuilder lost the built-in entries")
	}
	if uuidHostType.internID() != uuidHostID || jsonpathHostType.internID() != jsonpathHostID {
		t.Fatalf("a built-in's interned id moved")
	}
}

// A host type naming a codec: an unknown one is 42883, one not offered 0A000; a built-in's name is
// 42710 and the reserved component 22023 for a host; a GiST opclass on a built-in is 42501.
func TestHostCodecTypeRegistration(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	wantCode(t, b.RegisterType(NewHostCodecType("nodate", "test/x", "nope_io")), "42883")
	wantCode(t, b.RegisterType(NewHostCodecType("mytext", "test/x", "text_io")), "0A000")
	wantCode(t, b.RegisterType(NewHostCodecType("myjson", "test/x", "json_io")), "0A000")
	wantCode(t, b.RegisterType(NewHostCodecType("date", "test/x", "date_io")), "42710")
	wantCode(t, b.RegisterType(NewHostCodecType("jsonb", "test/x", "bytea_io")), "42710")
	wantCode(t, b.RegisterType(NewHostCodecType("isodate", "", "date_io")), "22023")
	wantCode(t, b.RegisterGistOpclass("uuid", &HostGistOpclass{Name: "u"}), "42501")
	iso := NewHostCodecType("isodate", "test/x", "date_io")
	if err := b.RegisterType(iso); err != nil {
		t.Fatal(err)
	}
	e := b.hostType("isodate")
	if e.class() != layoutInt32 || e.preloaded() || e.componentID != "test/x" {
		t.Fatalf("isodate registered as %+v", e)
	}
	if v, err := e.intInput("2024-02-29"); err != nil || e.intOutput(v) != "2024-02-29" {
		t.Fatalf("isodate's codec: %v %v", v, err)
	}
	if n, ok := iso.IntValue(0).HostInt(); !ok || n != 0 {
		t.Fatalf("an isodate value: %v %v", n, ok)
	}
}
