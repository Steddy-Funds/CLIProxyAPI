package auth

import (
	"context"
	"sync"
)

type openReports struct {
	mu      sync.Mutex
	open    int
	waiting []func()
}

func OpenUseReport(ctx context.Context) (reported func()) {
	call := childCallFrom(ctx)
	if call == nil {
		return func() {}
	}
	return call.reports.opened()
}

func WhenUseIsReported(ctx context.Context, do func()) {
	if call := childCallFrom(ctx); call != nil {
		call.reports.whenNoneIsOpen(do)
		return
	}
	do()
}

func (r *openReports) opened() (reported func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open++
	return sync.OnceFunc(r.closeOne)
}

func (r *openReports) closeOne() {
	r.mu.Lock()
	r.open--
	var due []func()
	if r.open == 0 {
		due, r.waiting = r.waiting, nil
	}
	r.mu.Unlock()
	for _, do := range due {
		do()
	}
}

func (r *openReports) whenNoneIsOpen(do func()) {
	r.mu.Lock()
	if r.open > 0 {
		r.waiting = append(r.waiting, do)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	do()
}
