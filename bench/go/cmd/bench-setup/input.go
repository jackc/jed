package main

import (
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"jed-bench/internal/bench"
)

// Every loader consumes the same typed stream. A leading "=" distinguishes
// empty text from NULL in normalized CSV.
func openRows(dir string, t *bench.Table) (pgx.CopyFromSource, func(), error) {
	if t.InputSHA256 == "" {
		return &copySource{stream: bench.NewRowStream(t)}, func() {}, nil
	}
	f, err := os.Open(filepath.Join(dir, t.Name+".csv"))
	if err != nil {
		return nil, nil, err
	}
	digest := sha256.New()
	reader := csv.NewReader(io.TeeReader(f, digest))
	reader.FieldsPerRecord = len(t.Column)
	return &inputRows{reader: reader, table: t, digest: digest}, func() { f.Close() }, nil
}

type inputRows struct {
	reader *csv.Reader
	table  *bench.Table
	digest hash.Hash
	count  int
	row    []any
	err    error
}

func (r *inputRows) Next() bool {
	record, err := r.reader.Read()
	if err == io.EOF {
		if r.count != r.table.Rows || fmt.Sprintf("%x", r.digest.Sum(nil)) != r.table.InputSHA256 {
			r.err = fmt.Errorf("%s: input row count or SHA-256 differs from datasets.toml", r.table.Name)
		}
		return false
	}
	if err != nil {
		r.err = err
		return false
	}
	r.count++
	r.row = make([]any, len(record))
	for i, s := range record {
		if s == "" {
			continue
		}
		if r.table.Column[i].Type == "text" {
			if !strings.HasPrefix(s, "=") || strings.ContainsRune(s, 0) {
				r.err = fmt.Errorf("%s: invalid text at row %d", r.table.Name, r.count)
				return false
			}
			r.row[i] = s[1:]
		} else {
			r.row[i], r.err = strconv.ParseInt(s, 10, 64)
			if r.err != nil {
				return false
			}
		}
	}
	return true
}
func (r *inputRows) Values() ([]any, error) { return r.row, nil }
func (r *inputRows) Err() error             { return r.err }
