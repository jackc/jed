package jed

import (
	"math"
	"testing"
)

// Only the host API can supply the three pieces of an array independently.
func TestArrayShapeConstructor(t *testing.T) {
	t.Parallel()
	values := []Value{IntValue(1), NullValue(), IntValue(3), IntValue(4)}
	s := dbExt(t, NewEnvironment())
	for _, tc := range []struct {
		a    ArrayVal
		want string
	}{
		{ArrayVal{}, "{}"},
		{ArrayVal{[]int{4}, []int32{1}, values}, ArrayValue(values).String()},
		{ArrayVal{[]int{2, 2}, []int32{0, -1}, values}, "[0:1][-1:0]={{1,NULL},{3,4}}"},
		{ArrayVal{[]int{1}, []int32{math.MinInt32}, values[:1]}, "[-2147483648:-2147483648]={1}"},
		{ArrayVal{[]int{1}, []int32{math.MaxInt32 - 1}, values[:1]}, "[2147483646:2147483646]={1}"},
	} {
		v, err := tc.a.Value()
		if err != nil {
			t.Fatal(err)
		}
		if got := oneValP(t, s, "SELECT $1::i64[]", v).String(); got != tc.want {
			t.Errorf("array parameter = %s, want %s", got, tc.want)
		}
	}
	for _, tc := range []struct {
		a    ArrayVal
		code string
	}{
		{ArrayVal{nil, nil, values[:1]}, "2202E"},
		{ArrayVal{nil, []int32{1}, nil}, "2202E"},
		{ArrayVal{[]int{1}, nil, values[:1]}, "2202E"},
		{ArrayVal{[]int{0}, []int32{1}, nil}, "2202E"},
		{ArrayVal{[]int{-1}, []int32{0}, values[:1]}, "2202E"},
		{ArrayVal{[]int{1}, []int32{1}, nil}, "2202E"},
		{ArrayVal{[]int{2, 3}, []int32{0, 0}, values}, "2202E"},
		{ArrayVal{[]int{math.MaxInt, math.MaxInt}, []int32{0, 0}, values[:1]}, "2202E"},
		{ArrayVal{[]int{1, 1, 1, 1, 1, 1, 1}, nil, nil}, "54000"},
		{ArrayVal{[]int{1}, []int32{math.MaxInt32}, values[:1]}, "54000"},
	} {
		_, err := tc.a.Value()
		wantCode(t, err, tc.code)
	}
	// Exercise the exact size boundary without allocating a huge slice.
	if err := checkArrayShape([]int{arrayMaxSize}, []int32{1}, arrayMaxSize, arrayNewUpper); err != nil {
		t.Fatal(err)
	}
	wantCode(t, checkArrayShape([]int{arrayMaxSize + 1}, []int32{1}, arrayMaxSize+1, arrayNewUpper), "54000")
}

func TestArrayShapeHostBoundaries(t *testing.T) {
	t.Parallel()
	// Exercise the raw paths without passing through the public constructor.
	bad := arrayValueOf(&ArrayVal{Dims: []int{2}, Lbounds: []int32{1}, Elements: []Value{IntValue(1)}})
	broken := NewHostFunction("broken", []string{"i32"}, "i32[]", func(_ *HostContext, _ []Value) (Value, error) {
		return bad, nil
	})
	s := dbExt(t, envWith(t, broken, NewHostFunction("pass_array", []string{"i32[]"}, "i32[]", identityKernel)))
	wantErrP(t, s, "SELECT $1::i32[]", "2202E", bad)
	wantErrP(t, s, "SELECT broken(1)", "2202E")
	v := oneVal(t, s, "SELECT array_prepend(0, '[2147483645:2147483646]={1,2}'::i32[])")
	if got := oneValP(t, s, "SELECT pass_array($1::i32[])", v); got.String() != v.String() {
		t.Errorf("upper subscript changed in host round-trip: %s", got.String())
	}
}
