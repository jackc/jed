package jed

import (
	"reflect"
	"slices"
	"testing"
)

// rExpr.children is the one list of an expression node's subexpressions that the generic walkers
// (touched columns, correlation, folding, estimates) range over. A field holding an expression that
// it does not visit hides columns from the planner: subscripts once were, and an ON or a subquery
// reading a column only through one gave wrong rows. Plant a node in every such field of rExpr and
// require children to find it.
func TestRExprChildrenVisitsEveryField(t *testing.T) {
	node := reflect.TypeFor[*rExpr]()
	// plant returns a value of type ty holding fresh nodes, or false when ty holds none.
	var planted []*rExpr
	var plant func(ty reflect.Type) (reflect.Value, bool)
	plant = func(ty reflect.Type) (reflect.Value, bool) {
		switch {
		case ty == node:
			e := &rExpr{kind: reColumn, index: len(planted)}
			planted = append(planted, e)
			return reflect.ValueOf(e), true
		case ty.Kind() == reflect.Slice:
			if elem, ok := plant(ty.Elem()); ok {
				return reflect.Append(reflect.MakeSlice(ty, 0, 1), elem), true
			}
		case ty.Kind() == reflect.Struct:
			v, found := reflect.New(ty).Elem(), false
			for i := range ty.NumField() {
				if f, ok := plant(ty.Field(i).Type); ok {
					setField(v.Field(i), f)
					found = true
				}
			}
			return v, found
		}
		return reflect.Value{}, false
	}
	var parent rExpr
	v := reflect.ValueOf(&parent).Elem()
	for i := range v.NumField() {
		planted = nil
		f, ok := plant(v.Type().Field(i).Type)
		if !ok {
			continue
		}
		parent = rExpr{}
		setField(v.Field(i), f)
		if got := slices.Collect(parent.children); !slices.Equal(got, planted) {
			t.Errorf("children skips an expression in rExpr.%s", v.Type().Field(i).Name)
		}
	}
}

// setField assigns an unexported field.
func setField(field, value reflect.Value) {
	reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem().Set(value)
}
