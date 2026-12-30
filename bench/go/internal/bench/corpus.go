package bench

import (
	"fmt"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// Corpus mirrors bench/corpus/benchmarks.toml (spec/design/benchmarks.md §3).
type Corpus struct {
	SchemaVersion int     `toml:"schema_version"`
	Bench         []Bench `toml:"bench"`
}

// Step binds a subset of the iteration's parameters to a prepared statement.
type Step struct {
	SQL   string `toml:"sql"`
	Args  []int  `toml:"args"`
	Query bool   `toml:"query"`
}

// Bench is one benchmark definition.
type Bench struct {
	Name              string              `toml:"name"`
	Description       string              `toml:"description"`
	Dataset           string              `toml:"dataset"`
	Kind              string              `toml:"kind"` // query | transaction | write_rollback | write_durable | concurrent_read | concurrent_write | cold_open
	SQL               string              `toml:"sql"`
	Warmup            int                 `toml:"warmup"`
	Iterations        int                 `toml:"iterations"`
	TimeMS            int64               `toml:"time_ms"`
	CheckIterations   int                 `toml:"check_iterations"`
	UnorderedRows     bool                `toml:"unordered_rows"`
	RealText          int                 `toml:"real_text"`
	Seed              uint64              `toml:"seed"`
	ExpectRowsPerIter int                 `toml:"expect_rows_per_iter"` // 0 = unchecked
	Engines           []string            `toml:"engines"`              // empty = all
	Batch             int                 `toml:"batch"`                // write kinds: statements per iteration
	Readers           int                 `toml:"readers"`              // concurrent_read: reader Sessions
	Writers           int                 `toml:"writers"`              // concurrent_write: writer Sessions (benchmarks.md §8.1.1)
	CommitDurability  string              `toml:"commit_durability"`    // concurrent_write: visible (default) | local
	HostFunctions     bool                `toml:"host_functions"`       // calls the bench host functions (benchmarks.md §8.2)
	Relaxed           bool                `toml:"relaxed"`              // write_durable under relaxed durability (benchmarks.md §8)
	CacheBytes        int                 `toml:"cache_bytes"`          // jed page-cache budget for this bench; 0 = default (benchmarks.md §8.1)
	SetupSQL          []string            `toml:"setup_sql"`            // write kinds: run once before warmup
	SQLOverride       map[string]string   `toml:"sql_override"`
	SetupSQLOverride  map[string][]string `toml:"setup_sql_override"`
	Step              []Step              `toml:"step"`
	ObserverSQL       string              `toml:"observer_sql"`
	VerifySQL         string              `toml:"verify_sql"`
	Param             []Param             `toml:"param"`
}

// Param is one $N parameter generator.
type Param struct {
	Gen    string `toml:"gen"` // int_uniform | serial | text | int_window | int_array
	Min    int64  `toml:"min"`
	Max    int64  `toml:"max"`
	Start  int64  `toml:"start"`
	MinLen int64  `toml:"min_len"`
	MaxLen int64  `toml:"max_len"`
	// int_window: base is the 0-based index of an EARLIER param; the value is that param's value +
	// int_uniform(off_min, off_max). Lets a bench express a selective fixed-width range around a base
	// param (`col BETWEEN $1 AND $2` with $2 = $1 + [off_min, off_max]) — both endpoints const-sources.
	Base   int64 `toml:"base"`
	OffMin int64 `toml:"off_min"`
	OffMax int64 `toml:"off_max"`
	// int_array: a one-dimensional bigint array bound as one parameter — its length drawn from
	// int_uniform(min_len, max_len), then each element from int_uniform(elem_min, elem_max).
	ElemMin int64 `toml:"elem_min"`
	ElemMax int64 `toml:"elem_max"`
}

// HasArrayParam reports a bench that binds an int_array parameter, which a driver without
// ArrayParamEngine skips.
func (b *Bench) HasArrayParam() bool {
	for _, p := range b.Param {
		if p.Gen == "int_array" {
			return true
		}
	}
	return false
}

// SQLFor returns the bench's SQL for an engine, honoring sql_override.
func (b *Bench) SQLFor(engine string) string {
	if s, ok := b.SQLOverride[engine]; ok {
		return s
	}
	return b.SQL
}

// SetupSQLFor returns the bench's setup statements for an engine, honoring the override.
func (b *Bench) SetupSQLFor(engine string) []string {
	if s, ok := b.SetupSQLOverride[engine]; ok {
		return s
	}
	return b.SetupSQL
}

// RunsOn reports whether the bench applies to an engine (empty allowlist = all).
func (b *Bench) RunsOn(engine string) bool {
	if len(b.Engines) == 0 {
		return true
	}
	for _, e := range b.Engines {
		if e == engine {
			return true
		}
	}
	return false
}

// LoadCorpus parses <corpusDir>/benchmarks.toml.
func LoadCorpus(corpusDir string) (*Corpus, error) {
	var c Corpus
	if _, err := toml.DecodeFile(filepath.Join(corpusDir, "benchmarks.toml"), &c); err != nil {
		return nil, err
	}
	if c.SchemaVersion != 1 {
		return nil, fmt.Errorf("benchmarks.toml: unsupported schema_version %d", c.SchemaVersion)
	}
	for i := range c.Bench {
		b := &c.Bench[i]
		switch b.Kind {
		case "cost", "transaction":
			if len(b.Step) == 0 || (b.Kind == "transaction" && (b.Dataset != "scratch" || b.VerifySQL == "")) {
				return nil, fmt.Errorf("bench %q: transaction requires scratch, steps and verify_sql", b.Name)
			}
			for _, step := range b.Step {
				for _, index := range step.Args {
					if index < 1 || index > len(b.Param) {
						return nil, fmt.Errorf("bench %q: invalid parameter %d", b.Name, index)
					}
				}
			}
		case "query", "write_rollback", "write_durable", "concurrent_read", "concurrent_write", "cold_open":
		default:
			return nil, fmt.Errorf("bench %q: unknown kind %q", b.Name, b.Kind)
		}
		if b.Kind == "cold_open" && (b.Dataset == "scratch" || len(b.SetupSQL) > 0 || len(b.SetupSQLOverride) > 0) {
			return nil, fmt.Errorf("bench %q: cold_open needs a generated dataset and no setup_sql", b.Name)
		}
		if b.Kind == "write_rollback" && b.Batch <= 0 {
			return nil, fmt.Errorf("bench %q: write_rollback requires batch > 0", b.Name)
		}
		if b.Kind == "concurrent_write" && (b.Writers <= 0 || b.Dataset != "scratch" || !isInsert(b.SQL)) {
			return nil, fmt.Errorf("bench %q: concurrent_write requires writers > 0, the scratch dataset and an INSERT", b.Name)
		}
		if b.Kind == "concurrent_read" && b.Readers <= 0 {
			return nil, fmt.Errorf("bench %q: concurrent_read requires readers > 0", b.Name)
		}
	}
	return &c, nil
}

// ParamStream draws the per-iteration argument lists for a bench: one shared PRNG
// consumed continuously across warmup + measured iterations, serial counters advancing
// per statement (spec/design/benchmarks.md §3/§4). Args are i64 or string.
type ParamStream struct {
	params  []Param
	prng    *Prng
	serials []int64
}

// NewParamStream starts the stream for one bench.
func NewParamStream(b *Bench) *ParamStream {
	s := &ParamStream{params: b.Param, prng: NewPrng(b.Seed), serials: make([]int64, len(b.Param))}
	for i, p := range b.Param {
		if p.Gen == "serial" {
			s.serials[i] = p.Start
		}
	}
	return s
}

// Next draws one statement's arguments.
func (s *ParamStream) Next() []any {
	args := make([]any, len(s.params))
	for i, p := range s.params {
		switch p.Gen {
		case "serial":
			args[i] = s.serials[i]
			s.serials[i]++
		case "int_uniform":
			args[i] = s.prng.IntUniform(p.Min, p.Max)
		case "int_window":
			args[i] = args[p.Base].(int64) + s.prng.IntUniform(p.OffMin, p.OffMax)
		case "text":
			args[i] = s.prng.Text(p.MinLen, p.MaxLen)
		case "int_array":
			arr := make([]int64, s.prng.IntUniform(p.MinLen, p.MaxLen))
			for j := range arr {
				arr[j] = s.prng.IntUniform(p.ElemMin, p.ElemMax)
			}
			args[i] = arr
		default:
			panic("unknown param gen " + p.Gen)
		}
	}
	return args
}
