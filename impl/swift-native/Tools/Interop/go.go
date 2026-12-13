// Opt-in interchange transport. All SQL/storage operations use the public API.
package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
	"github.com/jackc/jed/impl/go/hostext/layouts"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

func decode(s string) (string, error) {
	b, e := hex.DecodeString(s)
	if e != nil {
		return "", e
	}
	if !utf8.Valid(b) {
		return "", fmt.Errorf("invalid UTF-8")
	}
	return string(b), nil
}
func cred(kind, encoded string) (*jed.Credential, error) {
	switch kind {
	case "plain":
		return nil, nil
	case "pass":
		s, e := decode(encoded)
		if e != nil {
			return nil, e
		}
		return jed.PassphraseCredential(s), nil
	case "key":
		b, e := hex.DecodeString(encoded)
		if e != nil || len(b) != 32 {
			return nil, fmt.Errorf("invalid key")
		}
		var k [32]byte
		copy(k[:], b)
		return jed.KeyCredential(k), nil
	default:
		return nil, fmt.Errorf("invalid credential kind")
	}
}
func failure(e error) {
	var engine *jed.EngineError
	code := "XXXXX"
	if errors.As(e, &engine) {
		code = engine.Code()
	}
	fmt.Printf("ERR\t%s\t%s\n", code, hex.EncodeToString([]byte(e.Error())))
}
func main() {
	if e := run(); e != nil {
		failure(e)
		os.Exit(1)
	}
}
func run() error {
	a := os.Args[1:]
	if len(a) != 6 {
		return fmt.Errorf("expected action path fixtures credential-kind credential-hex environment")
	}
	b := jed.NewEnvironmentBuilder()
	if a[5] != "empty" {
		u, e := os.ReadFile(filepath.Join(a[2], "unicode.jucd"))
		if e != nil {
			return e
		}
		if e = b.LoadUnicodeData(u); e != nil {
			return e
		}
		z, e := os.ReadFile(filepath.Join(a[2], "tzdata.jtz"))
		if e != nil {
			return e
		}
		if e = b.LoadTimeZoneData(z); e != nil {
			return e
		}
	}
	if a[5] == "full" {
		if err := b.RegisterType(jed.NewHostIntType("cents", "jed.test/cents", jed.HostInt64,
			func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) },
			func(v int64) string { return strconv.FormatInt(v, 10) })); err != nil {
			return err
		}
		if err := b.RegisterFunction(jed.NewHostFunction("cent_val", []string{"cents"}, "i64", func(_ *jed.HostContext, v []jed.Value) (jed.Value, error) {
			n, ok := v[0].HostInt()
			if !ok {
				return jed.Value{}, fmt.Errorf("expected cents")
			}
			return jed.IntValue(n), nil
		}).WithVolatility(jed.VolatilityImmutable).WithComponentID("jed.test/cent_val")); err != nil {
			return err
		}
		f := jed.NewHostFunction("geo_hash", []string{"i64"}, "i64", func(_ *jed.HostContext, v []jed.Value) (jed.Value, error) {
			var n int64
			if e := v[0].Scan(&n); e != nil {
				return jed.Value{}, e
			}
			if n > 922337203685477580 || n < -922337203685477580 {
				return jed.Value{}, fmt.Errorf("host overflow")
			}
			return jed.IntValue(n * 10), nil
		}).WithVolatility(jed.VolatilityImmutable).WithComponentID("com.example/geo_hash").WithSemanticVersion(1)
		if e := b.RegisterFunction(f); e != nil {
			return e
		}
		for _, generic := range []*jed.HostFunction{
			jed.NewHostFunction("gen_hash", []string{"family:integer"}, "same_as_input", func(_ *jed.HostContext, v []jed.Value) (jed.Value, error) {
				var n int64
				if err := v[0].Scan(&n); err != nil {
					return jed.Value{}, err
				}
				return jed.IntValue(n * 10), nil
			}),
			jed.NewHostFunction("gen_first", []string{"anyarray"}, "anyelement", func(_ *jed.HostContext, v []jed.Value) (jed.Value, error) {
				var a jed.ArrayVal
				if err := v[0].Scan(&a); err != nil || len(a.Elements) == 0 {
					return jed.NullValue(), err
				}
				return a.Elements[0], nil
			}),
			jed.NewHostFunction("gen_mix", []string{"family:integer", "i64"}, "i64", func(_ *jed.HostContext, v []jed.Value) (jed.Value, error) {
				var a, b int64
				if err := v[0].Scan(&a); err != nil {
					return jed.Value{}, err
				}
				if err := v[1].Scan(&b); err != nil {
					return jed.Value{}, err
				}
				return jed.IntValue(a + b), nil
			}),
		} {
			if err := b.RegisterFunction(generic.WithVolatility(jed.VolatilityImmutable).WithComponentID("com.example/gen").WithSemanticVersion(1)); err != nil {
				return err
			}
		}
		// The example extensions the host-type fixtures need (host-types.md §11).
		if e := inet.Register(b); e != nil {
			return e
		}
		if e := layouts.Register(b); e != nil {
			return e
		}
	}
	jed.SetInsecureSeededKeyEntropyForTooling(b, 0x4a454442)
	env := b.Build()
	c, e := cred(a[3], a[4])
	if e != nil {
		return e
	}
	kdf := jed.Argon2Params{MemoryKiB: 32, Iterations: 1, Parallelism: 1}
	var db *jed.Database
	switch a[0] {
	case "create":
		db, e = jed.Create(a[1], jed.CreateOptions{PageSize: 1024, KDF: kdf, Open: jed.OpenOptions{Environment: env, Credential: c, Locking: jed.LockingNone, ScratchEncryption: jed.ScratchEncryptionOn}})
	case "open":
		db, e = jed.Open(a[1], jed.OpenOptions{Environment: env, Credential: c, Locking: jed.LockingNone, ScratchEncryption: jed.ScratchEncryptionOn})
	default:
		return fmt.Errorf("invalid action")
	}
	if e != nil {
		return e
	}
	defer db.Close()
	fmt.Println("READY")
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 65536), 16*1024*1024)
	for input.Scan() {
		f := strings.Split(input.Text(), "\t")
		arity := map[string]int{"EXEC": 2, "QUERY": 2, "ATTACH": 4, "REWRAP": 3, "UPGRADE": 1, "CLOSE": 1}
		if arity[f[0]] != len(f) {
			failure(fmt.Errorf("invalid command arity"))
			continue
		}
		result := ""
		e = nil
		switch f[0] {
		case "EXEC":
			var s string
			s, e = decode(f[1])
			if e == nil {
				_, e = db.Exec(context.Background(), s)
			}
		case "QUERY":
			var s string
			s, e = decode(f[1])
			if e == nil {
				result, e = query(db, s)
			}
		case "ATTACH":
			if len(f) != 4 {
				e = fmt.Errorf("invalid attach")
				break
			}
			var p string
			var c *jed.Credential
			p, e = decode(f[1])
			if e == nil {
				c, e = cred(f[2], f[3])
			}
			if e == nil {
				e = db.Attach(context.Background(), "aux", jed.AttachFile(p, jed.AttachFileOptions{Locking: jed.LockingNone}).WithCredential(c), jed.AttachOptions{})
			}
		case "REWRAP":
			var c *jed.Credential
			c, e = cred(f[1], f[2])
			if e == nil {
				e = db.ChangeCredential(context.Background(), "main", c, kdf)
			}
		case "UPGRADE":
			_, e = db.UpgradeCollations(context.Background())
		case "CLOSE":
			e = db.Close()
			if e != nil {
				return e
			}
			fmt.Println("OK\t")
			return nil
		default:
			e = fmt.Errorf("unknown interop command")
		}
		if e != nil {
			failure(e)
		} else {
			fmt.Printf("OK\t%s\n", result)
		}
	}
	return input.Err()
}
func query(db *jed.Database, sql string) (string, error) {
	rows, e := db.Query(context.Background(), sql)
	if e != nil {
		return "", e
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		v, e := rows.Values()
		if e != nil {
			return "", e
		}
		fields := make([]string, len(v))
		for i, value := range v {
			if value == nil {
				fields[i] = "-"
			} else if s, ok := value.(string); ok {
				fields[i] = hex.EncodeToString([]byte(s))
			} else {
				return "", fmt.Errorf("interop QUERY requires text fields, got %T", value)
			}
		}
		out = append(out, strings.Join(fields, ":"))
	}
	if e = rows.Err(); e != nil {
		return "", e
	}
	return fmt.Sprintf("%d;%s", len(out), strings.Join(out, ",")), nil
}
