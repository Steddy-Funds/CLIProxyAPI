package auth

import (
	"context"
	"slices"
	"sync"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type childTurns struct {
	mu                sync.Mutex
	notSent           *ChildCall
	waiting, running  []*ChildCall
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
	t.sent()
	t.notSent = call
}

func (t *childTurns) Sent() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent()
}

func (t *childTurns) sent() {
	if t.notSent != nil {
		t.waiting, t.notSent = append(t.waiting, t.notSent), nil
	}
}

func (t *childTurns) AnsweredHere() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.notSent.End()
	t.notSent = nil
}

func (t *childTurns) Started(connection context.Context) (turn context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toldByTheExecutor = true
	endAll(t.running)
	taken := t.leadToTheNextResponse()
	t.running, t.waiting = t.waiting[:taken:taken], t.waiting[taken:]
	if taken == 0 {
		return connection
	}
	return context.WithValue(connection, childCallContextKey{}, t.running[taken-1])
}

func (t *childTurns) leadToTheNextResponse() (calls int) {
	if create := slices.IndexFunc(t.waiting, isACreate); create >= 0 {
		return create + 1
	}
	if notAccepted := slices.IndexFunc(t.waiting, isNotAccepted); notAccepted > 0 {
		return notAccepted
	} else if notAccepted == 0 {
		return 1
	}
	return len(t.waiting)
}

func isACreate(call *ChildCall) bool     { return !call.steers }
func isAccepted(call *ChildCall) bool    { return call.steers && call.accepted }
func isNotAccepted(call *ChildCall) bool { return call.steers && !call.accepted }

func (t *childTurns) Ended() {
	t.mu.Lock()
	defer t.mu.Unlock()
	endAll(t.running)
	t.running = nil
}

func (t *childTurns) Refused() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOneWaiting(slices.IndexFunc(t.waiting, isACreate))
}

func (t *childTurns) SteerAccepted() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if at := slices.IndexFunc(t.waiting, isNotAccepted); at >= 0 {
		t.waiting[at].accepted = true
	}
}

func (t *childTurns) SteerFailed(afterItWasAccepted bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	couldHaveFailed := isNotAccepted
	if afterItWasAccepted {
		couldHaveFailed = isAccepted
	}
	t.endOneWaiting(slices.IndexFunc(t.waiting, couldHaveFailed))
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
	t.notSent.End()
	t.running, t.waiting, t.notSent = nil, nil, nil
}

func endAll(calls []*ChildCall) {
	for _, call := range calls {
		call.End()
	}
}
