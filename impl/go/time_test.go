package jed

// Cross-check: the Go time parser/renderer/typmod rounding reproduces the byte-exact vectors in
// spec/encoding/times.toml (CLAUDE.md §8, spec/design/time.md) — identical to the Rust/TS cores.
// Reuses the timestamp vector helpers (parseInlineFields / unquote / stripComment). Test-only.

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// readTimeCases scans times.toml's [[parse]] / [[parse_error]] / [[render]] / [[typmod]] groups.
func readTimeCases(t *testing.T) []tsCase {
	t.Helper()
	path := specPath(t, "encoding/times.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []tsCase
	section, typ := "", ""
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]"):
			section, typ = strings.TrimSuffix(strings.TrimPrefix(line, "[["), "]]"), ""
		case strings.HasPrefix(line, "type ="):
			typ = unquote(strings.TrimSpace(stripComment(strings.TrimPrefix(line, "type ="))))
		case strings.HasPrefix(line, "{"):
			if section != "" && typ != "" {
				out = append(out, tsCase{section: section, typ: typ, fields: parseInlineFields(line)})
			}
		}
	}
	return out
}

func TestTimeVectors(t *testing.T) {
	t.Parallel()
	cases := readTimeCases(t)
	seen := map[string]int{}
	for _, c := range cases {
		if c.typ != "time" {
			t.Fatalf("unexpected vector type %q", c.typ)
		}
		seen[c.section]++
		switch c.section {
		case "parse":
			in := unquote(c.fields["input"])
			want, _ := strconv.ParseInt(c.fields["micros"], 10, 64)
			got, err := parseTime(in)
			switch {
			case err != nil:
				t.Errorf("parse %q: unexpected error %v", in, err)
			case got != want:
				t.Errorf("parse %q = %d, want %d", in, got, want)
			default:
				// Every parse vector round-trips: render then re-parse yields the same value.
				back, err := parseTime(renderTime(got))
				if err != nil || back != got {
					t.Errorf("round trip %d: got %d, %v", got, back, err)
				}
			}
		case "parse_error":
			in := unquote(c.fields["input"])
			want := unquote(c.fields["error"])
			_, err := parseTime(in)
			ee, ok := err.(*EngineError)
			if !ok {
				t.Errorf("parse %q: expected error %s, got %v", in, want, err)
			} else if ee.Code() != want {
				t.Errorf("parse %q: error %s, want %s", in, ee.Code(), want)
			}
		case "render":
			m, _ := strconv.ParseInt(c.fields["micros"], 10, 64)
			want := unquote(c.fields["text"])
			if got := renderTime(m); got != want {
				t.Errorf("render %d = %q, want %q", m, got, want)
			}
		case "typmod":
			m, _ := strconv.ParseInt(c.fields["micros"], 10, 64)
			p, _ := strconv.ParseInt(c.fields["precision"], 10, 64)
			want, _ := strconv.ParseInt(c.fields["result"], 10, 64)
			if got := adjustTimeForTypmod(m, uint8(p)); got != want {
				t.Errorf("round %d to %d = %d, want %d", m, p, got, want)
			}
		default:
			t.Fatalf("unexpected vector section %q", c.section)
		}
	}
	for _, s := range []string{"parse", "parse_error", "render", "typmod"} {
		if seen[s] == 0 {
			t.Errorf("no %s vectors parsed", s)
		}
	}
}
