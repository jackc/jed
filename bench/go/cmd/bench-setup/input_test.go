package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"jed-bench/internal/bench"
)

func TestIntegerRows(t *testing.T) {
	const valid = "1,,0,-125\n"
	for _, tc := range []struct {
		name, input string
		rows        int
		invalid     bool
	}{
		{"valid", valid, 1, false},
		{"digest", "2,,0,-125\n", 1, true},
		{"truncated", valid, 2, true},
		{"width", "1,2\n", 1, true},
		{"text", "hello,,0,-125\n", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "trips.csv"), []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			table := bench.Table{Name: "trips", Rows: tc.rows, Column: make([]bench.Column, 4), InputSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(valid)))}
			stream, closeInput, err := openRows(dir, &table)
			if err != nil {
				t.Fatal(err)
			}
			defer closeInput()
			var rows [][]any
			for stream.Next() {
				row, err := stream.Values()
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, row)
			}
			if (stream.Err() != nil) != tc.invalid {
				t.Fatalf("unexpected input status %v", stream.Err())
			}
			if !tc.invalid && !reflect.DeepEqual(rows, [][]any{{int64(1), nil, int64(0), int64(-125)}}) {
				t.Fatalf("got %v", rows)
			}
		})
	}
}

func TestTextRows(t *testing.T) {
	const data = "1,=,,\"=O'Brien, Ltd\"\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "names.csv"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	text := bench.Column{Type: "text"}
	table := bench.Table{Name: "names", Rows: 1, Column: []bench.Column{{Type: "i64"}, text, text, text}, InputSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	stream, closeInput, err := openRows(dir, &table)
	if err != nil {
		t.Fatal(err)
	}
	defer closeInput()
	if !stream.Next() {
		t.Fatalf("missing row: %v", stream.Err())
	}
	row, err := stream.Values()
	if err != nil {
		t.Fatal(err)
	}
	var sql strings.Builder
	writeLiteralRow(&sql, row)
	if got := sql.String(); got != "(1, '', NULL, 'O''Brien, Ltd')" {
		t.Fatalf("bad literal %s", got)
	}
	if stream.Next() || stream.Err() != nil {
		t.Fatalf("bad end of input: %v", stream.Err())
	}
}
