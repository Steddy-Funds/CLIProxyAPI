package auth

import (
	"context"
	"slices"
	"sync"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type childTurns struct {
	mu                sync.Mutex
	running, waiting  []*ChildCall
	toldByTheExecutor bool
	closed            bool
}

var _ cliproxyexecutor.WebsocketTurns = (*childTurns)(nil)

func ThisTurnSteers(ctx context.Context) {
	if call := childCallFrom(ctx); call != nil {
		call.steers = true
	}
}

func (t *childTurns) admitted(call *ChildCall) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if call == nil {
		return
	}
	if t.closed {
		call.End()
		return
	}
	t.waiting = append(t.waiting, call)
}

func (t *childTurns) Started() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toldByTheExecutor = true
	endAll(t.running)
	taken := slices.IndexFunc(t.waiting, func(call *ChildCall) bool { return !call.steers })
	if taken < 0 {
		taken = len(t.waiting) - 1
	}
	t.running, t.waiting = t.waiting[:taken+1:taken+1], t.waiting[taken+1:]
}

func (t *childTurns) Ended() {
	t.mu.Lock()
	defer t.mu.Unlock()
	endAll(t.running)
	t.running = nil
}

func (t *childTurns) Refused() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOneWaiting(slices.IndexFunc(t.waiting, func(call *ChildCall) bool { return !call.steers }))
}

func (t *childTurns) SteerFailed() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOneWaiting(slices.IndexFunc(t.waiting, func(call *ChildCall) bool { return call.steers }))
}

func (t *childTurns) AnsweredHere() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOneWaiting(len(t.waiting) - 1)
}

func (t *childTurns) endOneWaiting(at int) {
	if at >= 0 {
		t.waiting[at].End()
		t.waiting = slices.Delete(t.waiting, at, at+1)
	}
}

func (t *childTurns) endedOnTheWayToTheClient() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.toldByTheExecutor {
		t.endEvery()
	}
}

func (t *childTurns) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.endEvery()
}

func (t *childTurns) endEvery() {
	endAll(t.running)
	endAll(t.waiting)
	t.running, t.waiting = nil, nil
}

func endAll(calls []*ChildCall) {
	for _, call := range calls {
		call.End()
	}
}
