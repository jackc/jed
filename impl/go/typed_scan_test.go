package jed

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Compare lazy cursor state after every pull, including after a speculative
// trap, and prove the successful probes actually reach a packed page.
func TestLeafTypedPull(t *testing.T) {
	s := laneSession(t, "typed.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY,p i32,q i32,a i16,b i64,x f32,y f64,s text,flag boolean)",
		"INSERT INTO r SELECT g, CASE WHEN g%13=0 THEN NULL ELSE g%101-50 END, CASE WHEN g%17=0 THEN NULL ELSE g%11-5 END, (g%101-50)::i16, (g%19-9)::i64*10000000000, (g%37-18)::f32, (g%13-6)::f64, CASE WHEN g%7=0 THEN NULL WHEN g%3=0 THEN '東京' ELSE 'red' END,CASE WHEN g%5=0 THEN NULL ELSE g%3=0 END FROM generate_series(1,1457) g",
	})
	for _, sql := range []string{
		"SELECT '東京東京東京東京東京東京'||id::text,s||'大阪大阪大阪大阪大阪大阪' FROM r WHERE '東東東東東東東東東東'||s LIKE '東%' ORDER BY id DESC LIMIT 601 OFFSET 99",
		"SELECT id,s||'!' FROM r WHERE s||'🦊🦊' < '東京🦊🦊' OR s IS NULL ORDER BY id LIMIT 21 OFFSET 251",
		"SELECT lower(s)||p::text,upper(s),flag::text, y::text FROM r WHERE upper(s)='RED' OR s IS NULL ORDER BY id DESC LIMIT 351 OFFSET 38",
		"SELECT lower(s)=upper(s), '東京'||s LIKE '東京東%', s||'' FROM r WHERE upper(s)||p::text NOT LIKE 'RED1%'",
		"SELECT CASE WHEN upper(s)='RED' THEN p ELSE q END,upper(s) IS NULL FROM r WHERE q=0 OR (p/q)::text<>'0'",
		"SELECT 'x'||(1/(id-125))::text FROM r LIMIT 10",
		"SELECT 'x'||p::text FROM r WHERE (1/(id-601))::text='0'",
		"SELECT flag,NOT flag,flag AND p<0,flag OR q=0 FROM r WHERE flag OR flag IS NULL ORDER BY id DESC LIMIT 523 OFFSET 67",
		"SELECT flag=FALSE,coalesce(flag,true),CASE WHEN flag THEN p>q ELSE NOT flag END FROM r WHERE NOT flag OR flag IS NULL",
		"SELECT flag AND 1/(id-610)>0 FROM r",
		"SELECT (p+1)*(q-3), -a, b+p, p%7 FROM r",
		"SELECT p FROM r WHERE id BETWEEN $1 AND $1+15 ORDER BY id",
		"SELECT p FROM r WHERE id<$1 OR id>1/($1-270) ORDER BY id",
		"SELECT CASE WHEN q=0 THEN 0 WHEN q IS NULL THEN -1 ELSE coalesce(p/q,4) END, nullif(q,1), coalesce(q,1/0) FROM r WHERE q IS NOT NULL",
		"SELECT CASE WHEN q=0 THEN NULL ELSE p/q END,coalesce(q,17),p::i64::i16,x::f64::f32,y::i32 FROM r WHERE coalesce(p,1)>0 ORDER BY id DESC LIMIT 517 OFFSET 12",
		"SELECT CASE WHEN q=0 THEN 0 ELSE p/q END FROM r WHERE nullif(q,1) IS NOT NULL",
		"SELECT nullif(p,1/(id-593)) FROM r",
		"SELECT (id*100)::i16 FROM r",
		"SELECT id,p FROM r WHERE p*q>10 ORDER BY id DESC",
		"SELECT id,p,q,p/q,p%q,(p+q)*2,s FROM r WHERE q<>0 AND p/q>1 ORDER BY id DESC LIMIT 75 OFFSET 80",
		"SELECT p*q, p>q, NOT(p<q OR p*q IS NULL), s LIKE '東%' FROM r WHERE (s LIKE '東%' OR q IS NULL) AND p+q<10 LIMIT 29 OFFSET 33",
		"SELECT id,a+b, x*x+y, -x, x/y, x*y<y FROM r WHERE y<>0 AND (p+q IS NULL OR x*x>y) ORDER BY id LIMIT 301 OFFSET 254",
		"SELECT id,p FROM r WHERE q=0 OR p/q>1 LIMIT 23 OFFSET 4",
		"SELECT 1/(id-5) FROM r ORDER BY id LIMIT 10 OFFSET 7",
		"SELECT 1/(id-125) FROM r LIMIT 10",
		"SELECT 1/(id-550),2147483647+(id-530) FROM r",
		"SELECT id,p*q FROM r WHERE 1/(id-612)>0",
	} {
		for _, budget := range []int64{0, 3, 170, 1031, -1027, 5321} {
			open := func(enable bool) (*Rows, *streamingCursor) {
				t.Helper()
				var params []Value
				if strings.Contains(sql, "$1") {
					params = []Value{IntValue(270)}
				}
				rows, err := s.queryValues(sql, params)
				if err != nil {
					t.Fatal(sql, err)
				}
				c, ok := rows.cursor.(*streamingCursor)
				if !ok || !c.trySelection {
					t.Fatalf("no streaming scan: %s", sql)
				}
				c.trySelection = enable
				c.meter.cancel = make(chan struct{})
				c.meter.lifetimeTotal = new(int64)
				if budget > 0 {
					c.meter.Limit = c.meter.Accrued + budget
				}
				if budget < 0 {
					c.meter.lifetimeLimit = -budget
				}
				return rows, c
			}
			a, x := open(true)
			b, y := open(false)
			used := false
			for {
				hit, want := a.Next(), b.Next()
				used = used || x.typed != nil && x.typed.bound && x.typed.batch.rows > 0
				if hit != want || a.Cost() != b.Cost() || x.passed != y.passed || x.meter.cancelSteps != y.meter.cancelSteps || fmt.Sprint(a.Err()) != fmt.Sprint(b.Err()) || hit && !reflect.DeepEqual(a.Row(), b.Row()) {
					t.Fatalf("%s budget %d: got %v cost %d passed %d err %v, want %v cost %d passed %d err %v", sql, budget, a.Row(), a.Cost(), x.passed, a.Err(), b.Row(), b.Cost(), y.passed, b.Err())
				}
				if !hit {
					break
				}
			}
			if budget == 0 && a.Err() == nil && !used {
				t.Fatalf("typed path not used: %s", sql)
			}
			_ = a.Close()
			_ = b.Close()
		}
	}
}

func TestLeafTypedScratchLimit(t *testing.T) {
	s := laneSession(t, "typed_slots.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, p i32)",
		"INSERT INTO r SELECT g,g FROM generate_series(1,1001) g",
	})
	// Each repeated addition gets its own result. All share one input.
	for _, n := range []int{maxTypedSlots, maxTypedSlots + 1} {
		rows, err := s.queryValues("SELECT p"+strings.Repeat("+p", n-1)+" FROM r ORDER BY id", nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 3; i++ {
			if !rows.Next() || rows.Row()[0].num != int64(i*n) {
				t.Fatalf("%d slots row %d: got %v, err %v", n, i, rows.Row(), rows.Err())
			}
		}
		c := rows.cursor.(*streamingCursor)
		if (c.typed != nil && c.typed.bound) != (n <= maxTypedSlots) {
			t.Fatalf("wrong admission for %d slots", n)
		}
		_ = rows.Close()
	}
}

func TestLeafTypedConsumers(t *testing.T) {
	s := laneSession(t, "typed_consumers.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY,p i32,q i32,x f32,y f64,s text)",
		"INSERT INTO r SELECT g, CASE WHEN g%13=0 THEN NULL ELSE g%101-50 END, CASE WHEN g%17=0 THEN NULL ELSE g%11-5 END, (g%37-18)::f32, (g%13-6)::f64, CASE WHEN g%3=0 THEN '東京' ELSE 'red' END FROM generate_series(1,1457) g",
	})
	for _, sql := range []string{
		"SELECT id,p,s FROM r WHERE q<>0 AND (p/q>3 OR s LIKE '東%')",
		"SELECT id,p,s FROM r WHERE q<>0 AND p/q>3 ORDER BY p,id LIMIT 7",
		"SELECT sum((p+q)*2),min(-p),max(p/q),count(*),sum(x*x+y) FROM r WHERE q<>0 AND p/q>3",
		"SELECT p,sum((p+q)*2),min(-p),max(p/q),count(*),sum(x*x+y) FROM r WHERE q<>0 AND NOT(p/q<=3 OR x*y>y) GROUP BY p ORDER BY p",
		"SELECT s,sum(p*q),sum((p-q)*(p+q)),count(x*y),avg(x*x+y) FROM r WHERE x*x>y GROUP BY s ORDER BY s",
	} {
		laneCheck(t, s, sql)
		laneCheckUnderBudgets(t, s, sql)
		laneSweepMaxCost(t, s, sql, 2701)
		laneSweepLifetime(t, s, sql, 3187)
	}
	for _, sql := range []string{
		"SELECT id FROM r WHERE 1/(id-616)>0",
		"SELECT id,p FROM r WHERE 1/(id-616)>0 ORDER BY p LIMIT 5",
		"SELECT sum((p+q)*2),max(2147483647+p) FROM r WHERE 1/(id-616)>0",
		"SELECT p,min(2147483647+(id-790)) FROM r WHERE id+q>2 GROUP BY p",
	} {
		laneMatchesRowPath(t, s, sql, "typed error order")
		laneSweepMaxCost(t, s, sql, 1973)
	}
}

func TestLeafTypedPrepared(t *testing.T) {
	s := laneSession(t, "typed_prepared.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, p i32)",
		"INSERT INTO r SELECT g,g FROM generate_series(1,1001) g",
	})
	stmt, err := s.Prepare("SELECT p+$1 FROM r WHERE p*$1>7 ORDER BY id LIMIT 20")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []int32{1, 7, 4} {
		rows, err := s.QueryPrepared(t.Context(), stmt, k)
		if err != nil {
			t.Fatal(err)
		}
		for i := int32(1); i <= 3; i++ {
			if !rows.Next() || rows.Row()[0].num != int64(7/k+i+k) {
				t.Fatalf("parameter %d row %d: got %v, err %v", k, i, rows.Row(), rows.Err())
			}
		}
		c := rows.cursor.(*streamingCursor)
		if c.typed == nil || !c.typed.bound || c.typed.left == 0 {
			t.Fatal("expected a partially consumed typed batch")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
