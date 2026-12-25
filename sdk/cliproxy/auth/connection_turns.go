package auth

import (
	"context"
	"slices"
	"sync"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type connectionTurns struct {
	mu                sync.Mutex
	latest, notSent   *admittedTurn
	waiting, running  []*admittedTurn
	toldByTheExecutor bool
	closed            bool
}

var _ cliproxyexecutor.WebsocketTurns = (*connectionTurns)(nil)

type admittedTurn struct {
	steers, accepted bool
	child            *ChildCall

	mu          sync.Mutex
	reservation View
	ended       bool
}

type admittedTurnContextKey struct{}

func withAdmittedTurn(ctx context.Context, turn *admittedTurn) context.Context {
	return context.WithValue(ctx, admittedTurnContextKey{}, turn)
}

func reserveForTheTurnOf(ctx context.Context, view View) {
	if turn, ok := ctx.Value(admittedTurnContextKey{}).(*admittedTurn); ok {
		turn.reserve(view)
	}
}

func (t *admittedTurn) reserve(view View) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if view.lease != t.reservation.lease {
		t.reservation.End()
	}
	t.reservation = view
	if t.ended {
		view.End()
	}
}

func (t *admittedTurn) reserved() View {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reservation
}

func (t *admittedTurn) end() {
	if t == nil {
		return
	}
	t.child.End()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = true
	t.reservation.End()
}

func (t *connectionTurns) admitted(turn *admittedTurn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		turn.end()
		return
	}
	t.latest = turn
	t.sent()
	t.notSent = turn
}

func (t *connectionTurns) Sent() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent()
}

func (t *connectionTurns) sent() {
	if t.notSent != nil {
		t.waiting, t.notSent = append(t.waiting, t.notSent), nil
	}
}

func (t *connectionTurns) AnsweredHere() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.notSent.end()
	t.notSent = nil
}

func (t *connectionTurns) Started(connection context.Context) (turn context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toldByTheExecutor = true
	endAll(t.running)
	taken := t.leadToTheNextResponse()
	t.running, t.waiting = t.waiting[:taken:taken], t.waiting[taken:]
	if taken == 0 || t.running[taken-1].child == nil {
		return connection
	}
	return context.WithValue(connection, childCallContextKey{}, t.running[taken-1].child)
}

func (t *connectionTurns) leadToTheNextResponse() (turns int) {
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

func isACreate(turn *admittedTurn) bool     { return !turn.steers }
func isAccepted(turn *admittedTurn) bool    { return turn.steers && turn.accepted }
func isNotAccepted(turn *admittedTurn) bool { return turn.steers && !turn.accepted }

func (t *connectionTurns) Ended() {
	t.mu.Lock()
	defer t.mu.Unlock()
	endAll(t.running)
	t.running = nil
}

func (t *connectionTurns) Refused() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOneWaiting(slices.IndexFunc(t.waiting, isACreate))
}

func (t *connectionTurns) SteerAccepted() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if at := slices.IndexFunc(t.waiting, isNotAccepted); at >= 0 {
		t.waiting[at].accepted = true
	}
}

func (t *connectionTurns) SteerFailed(afterItWasAccepted bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	couldHaveFailed := isNotAccepted
	if afterItWasAccepted {
		couldHaveFailed = isAccepted
	}
	t.endOneWaiting(slices.IndexFunc(t.waiting, couldHaveFailed))
}

func (t *connectionTurns) endOneWaiting(at int) {
	if at >= 0 {
		t.waiting[at].end()
		t.waiting = slices.Delete(t.waiting, at, at+1)
	}
}

func (t *connectionTurns) endedOnTheWayToTheClient() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.toldByTheExecutor {
		t.endEvery()
	}
}

func (t *connectionTurns) reservationOfTheTurnThatFails() View {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.toldByTheExecutor && len(t.running) > 0:
		return t.running[len(t.running)-1].reserved()
	case t.toldByTheExecutor && len(t.waiting) > 0:
		return t.waiting[0].reserved()
	}
	return t.latest.reserved()
}

func (t *connectionTurns) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.endEvery()
}

func (t *connectionTurns) endEvery() {
	endAll(t.running)
	endAll(t.waiting)
	t.notSent.end()
	t.running, t.waiting, t.notSent = nil, nil, nil
}

func endAll(turns []*admittedTurn) {
	for _, turn := range turns {
		turn.end()
	}
}
