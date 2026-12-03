package jed

// GIN jsonb_ops term vectors (spec/encoding/gin_jsonb_terms.toml, spec/design/gin.md §2.1/§4.1):
// each document's index term SET and each query key's term must be byte-exact against the shared
// vectors — the term bytes are the GIN entry keys, so this is a byte-level contract no corpus entry
// can observe (CLAUDE.md §8/§10).

import (
	"bytes"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"
)

type ginJsonbIndexVector struct {
	doc   string
	terms []string
}

type ginJsonbKeyVector struct {
	key  string
	term string
}

// readGinJsonbVectors is a line scanner for the vector file's narrow shape: `[[index]]` groups of a
// literal-string `doc = '…'` plus a multi-line `terms = [ "hex", … ]` array, and `[[key]]` groups of a
// basic-string `key = "…"` plus `term = "hex"`.
func readGinJsonbVectors(t *testing.T) ([]ginJsonbIndexVector, []ginJsonbKeyVector) {
	t.Helper()
	data, err := os.ReadFile(specPath(t, "encoding/gin_jsonb_terms.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var index []ginJsonbIndexVector
	var keys []ginJsonbKeyVector
	section := ""
	inTerms := false
	basic := func(s string) string {
		v, err := strconv.Unquote(s)
		if err != nil {
			t.Fatalf("bad TOML basic string %q: %v", s, err)
		}
		return v
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case inTerms:
			if line == "]" {
				inTerms = false
			} else if line != "" {
				cur := &index[len(index)-1]
				cur.terms = append(cur.terms, basic(strings.TrimSuffix(line, ",")))
			}
		case line == "[[index]]":
			section = "index"
			index = append(index, ginJsonbIndexVector{})
		case line == "[[key]]":
			section = "key"
			keys = append(keys, ginJsonbKeyVector{})
		case section == "index" && strings.HasPrefix(line, "doc = '"):
			index[len(index)-1].doc = strings.TrimSuffix(strings.TrimPrefix(line, "doc = '"), "'")
		case section == "index" && line == "terms = [":
			inTerms = true
		case section == "key" && strings.HasPrefix(line, "key = "):
			keys[len(keys)-1].key = basic(strings.TrimPrefix(line, "key = "))
		case section == "key" && strings.HasPrefix(line, "term = "):
			keys[len(keys)-1].term = basic(strings.TrimPrefix(line, "term = "))
		}
	}
	return index, keys
}

func TestGinJsonbTermVectors(t *testing.T) {
	t.Parallel()
	index, keys := readGinJsonbVectors(t)
	if len(index) == 0 || len(keys) == 0 {
		t.Fatalf("no vectors read (index=%d key=%d)", len(index), len(keys))
	}
	for _, v := range index {
		node, err := jsonbIn(v.doc)
		if err != nil {
			t.Fatalf("jsonbIn(%q): %v", v.doc, err)
		}
		var got []string
		for _, term := range ginJsonbIndexTerms(&node) {
			got = append(got, hex.EncodeToString(term))
		}
		if strings.Join(got, ",") != strings.Join(v.terms, ",") {
			t.Errorf("index terms of %.60q:\n got  %v\n want %v", v.doc, got, v.terms)
		}
	}
	for _, v := range keys {
		if got := hex.EncodeToString(ginJsonbKeyTerm(v.key)); got != v.term {
			t.Errorf("key term of %.60q: got %s want %s", v.key, got, v.term)
		}
	}
}

// TestJsonbKeyVectors checks the jsonb-order-preserving key vectors (spec/encoding/jsonb.toml,
// encoding.md §2.13): each document's key, the cases ascending, and a case marked `equal` sharing
// its predecessor's key.
func TestJsonbKeyVectors(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(specPath(t, "encoding/jsonb.toml"))
	if err != nil {
		t.Fatal(err)
	}
	type vector struct {
		doc, key string
		equal    bool
	}
	var cases []vector
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "[[case]]":
			cases = append(cases, vector{})
		case len(cases) == 0:
		case strings.HasPrefix(line, "doc = '"):
			cases[len(cases)-1].doc = strings.TrimSuffix(strings.TrimPrefix(line, "doc = '"), "'")
		case strings.HasPrefix(line, "key = "):
			k, err := strconv.Unquote(strings.TrimPrefix(line, "key = "))
			if err != nil {
				t.Fatalf("bad key line %q: %v", line, err)
			}
			cases[len(cases)-1].key = k
		case line == "equal = true":
			cases[len(cases)-1].equal = true
		}
	}
	if len(cases) <= 20 {
		t.Fatalf("only %d vectors read", len(cases))
	}
	var prev []byte
	for i, c := range cases {
		if c.doc == "" || c.key == "" {
			t.Fatalf("case %d incomplete: %+v", i, c)
		}
		node, err := jsonbIn(c.doc)
		if err != nil {
			t.Fatalf("jsonbIn(%q): %v", c.doc, err)
		}
		key := jsonbKey(&node)
		if got := hex.EncodeToString(key); got != c.key {
			t.Errorf("key of %q: got %s want %s", c.doc, got, c.key)
		}
		if i > 0 {
			cmp := bytes.Compare(prev, key)
			if c.equal && cmp != 0 {
				t.Errorf("%q should equal its predecessor", c.doc)
			} else if !c.equal && cmp >= 0 {
				t.Errorf("%q should sort after its predecessor", c.doc)
			}
		}
		prev = key
	}
}
