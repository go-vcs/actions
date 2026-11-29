package plan

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/go-vcs/actions/workflow"
)

// Combo is one matrix combination: Keys in a deterministic order (the axes in
// declaration order, then keys added by include entries in order).
type Combo struct {
	Keys   []string
	Values map[string]any
}

func (c Combo) clone() Combo {
	k := append([]string(nil), c.Keys...)
	v := make(map[string]any, len(c.Values))
	for a, b := range c.Values {
		v[a] = b
	}
	return Combo{Keys: k, Values: v}
}

func (c *Combo) set(k string, v any) {
	if _, ok := c.Values[k]; !ok {
		c.Keys = append(c.Keys, k)
	}
	c.Values[k] = v
}

// matrixExprs are the evaluated pieces of a matrix after expressions ran.
type matrixDef struct {
	order   []string
	axes    map[string][]any
	include []map[string]any
	exclude []map[string]any
}

func evalMatrix(m *workflow.Matrix, ev func(string) (any, error), b *budget) (*matrixDef, error) {
	d := &matrixDef{axes: map[string][]any{}}
	if m.Expr != "" {
		v, err := ev(m.Expr)
		if err != nil {
			return nil, err
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("matrix expression must produce an object")
		}
		// an object has no order: by the masked name, documented
		for _, k := range b.sortedKeys(obj) {
			switch k {
			case "include", "exclude":
				l, err := objectList(obj[k], k)
				if err != nil {
					return nil, err
				}
				if k == "include" {
					d.include = l
				} else {
					d.exclude = l
				}
			default:
				a, ok := obj[k].([]any)
				if !ok {
					return nil, fmt.Errorf("matrix axis %s must be an array", b.q(k))
				}
				d.order = append(d.order, k)
				d.axes[k] = a
			}
		}
		return d, nil
	}
	for _, k := range m.AxisOrder {
		if e := m.AxisExprs[k]; e != "" {
			v, err := ev(e)
			if err != nil {
				return nil, err
			}
			a, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("matrix axis %s must be an array", b.q(k))
			}
			d.order = append(d.order, k)
			d.axes[k] = a
			continue
		}
		d.order = append(d.order, k)
		d.axes[k] = m.Axes[k]
	}
	d.include, d.exclude = m.Include, m.Exclude
	for _, x := range []struct {
		src  string
		dst  *[]map[string]any
		name string
	}{{m.IncludeExpr, &d.include, "include"}, {m.ExcludeExpr, &d.exclude, "exclude"}} {
		if x.src == "" {
			continue
		}
		v, err := ev(x.src)
		if err != nil {
			return nil, err
		}
		if *x.dst, err = objectList(v, x.name); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func objectList(v any, name string) ([]map[string]any, error) {
	l, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("matrix %s must be an array of objects", name)
	}
	out := make([]map[string]any, len(l))
	for i, e := range l {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("matrix %s entries must be objects", name)
		}
		out[i] = m
	}
	return out, nil
}

// same compares two matrix values: JSON values, strings case-sensitively. It
// is a structural walk that charges what it reads (a node, and the bytes of a
// string up to the first difference), and stops at maxDepth: a comparison is
// never free, however large the values an expression built. A value of a type
// JSON has not is equal only to itself, by ==.
func (b *budget) same(x, y any) bool { return b.sameDeep(x, y, 0) }

func (b *budget) sameDeep(x, y any, depth int) bool {
	if depth > maxDepth {
		panic(stop{fmt.Errorf("matrix value nested deeper than %d", maxDepth)})
	}
	b.charge(1)
	switch v := x.(type) {
	case nil:
		return y == nil
	case string:
		w, ok := y.(string)
		if !ok {
			return false
		}
		b.charge(min(len(v), len(w)))
		return v == w
	case float64:
		w, ok := y.(float64)
		return ok && v == w
	case bool:
		w, ok := y.(bool)
		return ok && v == w
	case []any:
		w, ok := y.([]any)
		if !ok || len(v) != len(w) {
			return false
		}
		for i := range v {
			if !b.sameDeep(v[i], w[i], depth+1) {
				return false
			}
		}
		return true
	case map[string]any:
		w, ok := y.(map[string]any)
		if !ok || len(v) != len(w) {
			return false
		}
		// in key order, so the charge of a mismatch does not depend on the
		// map's iteration order
		b.charge(len(v))
		for _, k := range slices.Sorted(maps.Keys(v)) {
			b.charge(len(k) + 1)
			f, ok := w[k]
			if !ok || !b.sameDeep(v[k], f, depth+1) {
				return false
			}
		}
		return true
	}
	if t := reflect.TypeOf(x); t != nil && t.Comparable() && reflect.TypeOf(y) == t {
		return x == y
	}
	return false
}

// matchesAll reports whether c agrees with every key of entry; keys are the
// sorted keys of entry, computed once by the caller, not once a combination.
func (b *budget) matchesAll(c Combo, entry map[string]any, keys []string) bool {
	b.charge(len(entry))
	for _, k := range keys {
		v := entry[k]
		b.charge(len(k) + 1)
		cv, ok := c.Values[k]
		if !ok || !b.same(cv, v) {
			return false
		}
	}
	return true
}

// expand computes the combinations: the cartesian product of the axes (first
// axis varies slowest), minus the exclude entries, plus the include entries
// (added to every combination whose original axis values they agree with, or
// appended as a combination of their own). The count is checked against max
// before anything is built, and again after the includes.
func (d *matrixDef) expand(max int, b *budget) ([]Combo, error) {
	spend := b.charge
	total := 1
	for _, k := range d.order {
		n := len(d.axes[k])
		if n == 0 {
			return nil, fmt.Errorf("matrix axis %s is empty", b.q(k))
		}
		if total > max/n {
			return nil, fmt.Errorf("matrix has more than %d combinations", max)
		}
		total *= n
	}
	var combos []Combo
	if len(d.order) > 0 {
		combos = make([]Combo, 0, total)
		idx := make([]int, len(d.order))
		for {
			spend(len(d.order) + 2)
			c := Combo{Keys: make([]string, 0, len(d.order)), Values: make(map[string]any, len(d.order))}
			for i, k := range d.order {
				c.set(k, d.axes[k][idx[i]])
			}
			combos = append(combos, c)
			i := len(idx) - 1
			for ; i >= 0; i-- {
				idx[i]++
				if idx[i] < len(d.axes[d.order[i]]) {
					break
				}
				idx[i] = 0
			}
			if i < 0 {
				break
			}
		}
	}
	// the keys of an entry are sorted once, and only after its first charge: an
	// entry the budget cannot pay for is refused before it is touched
	exKeys := make([][]string, len(d.exclude))
	kept := combos[:0:0]
	for _, c := range combos {
		drop := false
		for i, e := range d.exclude {
			spend(len(e) + 1)
			if exKeys[i] == nil {
				exKeys[i] = slices.Sorted(maps.Keys(e))
			}
			if len(e) > 0 && b.matchesAll(c, e, exKeys[i]) {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, c)
		}
	}
	combos = kept
	original := len(combos)
	for _, e := range d.include {
		hit := false
		for i := 0; i < original; i++ {
			spend(len(d.order) + len(e) + 2)
			agree := true
			for _, k := range d.order {
				if v, ok := e[k]; ok && !b.same(combos[i].Values[k], v) {
					agree = false
					break
				}
			}
			if !agree {
				continue
			}
			hit = true
			for _, k := range b.sortedKeys(e) {
				if !inOrder(d.order, k) {
					combos[i].set(k, e[k])
				}
			}
		}
		if !hit {
			c := Combo{Values: make(map[string]any, len(e))}
			for _, k := range b.sortedKeys(e) {
				c.set(k, e[k])
			}
			combos = append(combos, c)
			if len(combos) > max {
				return nil, fmt.Errorf("matrix has more than %d combinations", max)
			}
		}
	}
	if len(combos) == 0 {
		return nil, fmt.Errorf("matrix produced no jobs")
	}
	return combos, nil
}

func inOrder(order []string, k string) bool { return hasString(order, k) }
