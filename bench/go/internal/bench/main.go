package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Main is the uniform binary entrypoint (spec/design/benchmarks.md §6):
//
//	bench-<engine> <corpus_dir> <data_dir> <out_path> [name_filter_substring]
//
// Progress goes to stderr; one JSONL Result per completed bench goes to out_path
// (append only when resuming validated results). Exits non-zero on any failure.
func Main(cfg Config) {
	if len(os.Args) < 4 || len(os.Args) > 5 {
		fmt.Fprintf(os.Stderr, "usage: %s <corpus_dir> <data_dir> <out_path> [name_filter]\n", os.Args[0])
		os.Exit(2)
	}
	corpusDir, dataDir, outPath := os.Args[1], os.Args[2], os.Args[3]
	filter := ""
	if len(os.Args) == 5 {
		filter = os.Args[4]
	}

	done := os.Getenv("JED_BENCH_DONE")
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if done != "" {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	out, err := os.OpenFile(outPath, flags, 0666)
	if err == nil {
		encoder := json.NewEncoder(out)
		err = Run(cfg, corpusDir, dataDir, filter, strings.Split(done, ","), func(r Result) error {
			return encoder.Encode(r)
		})
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
