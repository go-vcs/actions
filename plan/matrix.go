package plan

import (
	"fmt"
	"reflect"
	"sort"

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

func evalMatrix(m *workflow.Matrix, ev func(string) (any, error)) (*matrixDef, error) {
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
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys) // an object has no order: alphabetical, documented
		for _, k := range keys {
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
					return nil, fmt.Errorf("matrix axis %q must be an array", k)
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
				return nil, fmt.Errorf("matrix axis %q must be an array", k)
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

// same compares two matrix values: JSON values, strings case-sensitively.
func same(a, b any) bool { return reflect.DeepEqual(a, b) }

func matchesAll(c Combo, entry map[string]any) bool {
	for k, v := range entry {
		cv, ok := c.Values[k]
		if !ok || !same(cv, v) {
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
func (d *matrixDef) expand(max int, spend func(int) error) ([]Combo, error) {
	if spend == nil {
		spend = func(int) error { return nil }
	}
	total := 1
	for _, k := range d.order {
		n := len(d.axes[k])
		if n == 0 {
			return nil, fmt.Errorf("matrix axis %q is empty", k)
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
			if err := spend(len(d.order) + 2); err != nil {
				return nil, err
			}
			c := Combo{Values: make(map[string]any, len(d.order))}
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
	kept := combos[:0:0]
	for _, c := range combos {
		drop := false
		for _, e := range d.exclude {
			if err := spend(len(e) + 1); err != nil {
				return nil, err
			}
			if len(e) > 0 && matchesAll(c, e) {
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
			if err := spend(len(d.order) + len(e) + 2); err != nil {
				return nil, err
			}
			agree := true
			for _, k := range d.order {
				if v, ok := e[k]; ok && !same(combos[i].Values[k], v) {
					agree = false
					break
				}
			}
			if !agree {
				continue
			}
			hit = true
			for _, k := range sortedKeys(e) {
				if !inOrder(d.order, k) {
					combos[i].set(k, e[k])
				}
			}
		}
		if !hit {
			c := Combo{Values: make(map[string]any, len(e))}
			for _, k := range sortedKeys(e) {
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

func sortedKeys(m map[string]any) []string {
	k := make([]string, 0, len(m))
	for a := range m {
		k = append(k, a)
	}
	sort.Strings(k)
	return k
}
