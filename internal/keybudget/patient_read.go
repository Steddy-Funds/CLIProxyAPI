package keybudget

import "time"

type patientRead[T any] struct {
	key    string
	answer chan readAnswer[T]
}

type readAnswer[T any] struct {
	value T
	found bool
	err   error
}

func (r *patientRead[T]) load(store Store, key string) (T, bool, error) {
	var nothing T
	if r.answer != nil {
		select {
		case late := <-r.answer:
			r.answer = nil
			if r.key == key && late.err == nil {
				return late.value, late.found, nil
			}
		default:
			return nothing, false, errStoreSilent
		}
	}
	r.key, r.answer = key, make(chan readAnswer[T], 1)
	go readInto(r.answer, store, key)
	limit := time.NewTimer(loadingTimeout)
	defer limit.Stop()
	select {
	case read := <-r.answer:
		r.answer = nil
		return read.value, read.found, read.err
	case <-limit.C:
		return nothing, false, errStoreSilent
	}
}

func readInto[T any](answer chan<- readAnswer[T], store Store, key string) {
	answer <- orWhenItPanics(readAnswer[T]{err: errStoreBroke}, func() (read readAnswer[T]) {
		read.found, read.err = store.Load(key, &read.value)
		return read
	})
}
