package keybudget

import "slices"

type tally[K comparable, V any] struct {
	rows  []tallyRow[K, V]
	index map[K]int32
}

type tallyRow[K comparable, V any] struct {
	of  K
	sum V
}

func (t *tally[K, V]) sumOf(of K) *V {
	if t.index == nil {
		t.index = make(map[K]int32, len(t.rows))
		for i := range t.rows {
			t.index[t.rows[i].of] = int32(i)
		}
	}
	at, ok := t.index[of]
	if !ok {
		at = int32(len(t.rows))
		t.index[of] = at
		t.rows = append(t.rows, tallyRow[K, V]{of: of})
	}
	return &t.rows[at].sum
}

func (t *tally[K, V]) pack() {
	if t.index != nil {
		t.rows, t.index = slices.Clone(t.rows), nil
	}
}
