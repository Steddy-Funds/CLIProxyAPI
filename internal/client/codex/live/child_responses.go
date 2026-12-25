package live

import (
	"context"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type childResponses struct {
	manager *auth.Manager
	next    context.Context
	open    map[string]context.Context
	refused error
	ended   bool
}

func (u *callUsage) heldToTheChildsCap(manager *auth.Manager) *callUsage {
	if auth.ChildFromContext(u.ctx) != "" {
		u.calls = &childResponses{manager: manager, open: map[string]context.Context{}}
	}
	return u
}

func (u *callUsage) goesOnWithTheCallOf(connection context.Context) {
	if u == nil || u.calls == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.calls.next != nil || u.ended {
		auth.EndChildCall(connection)
		return
	}
	u.calls.next = auth.WithChildCallOf(u.ctx, connection)
}

func (r *childResponses) started(session context.Context, responseID string) context.Context {
	if r == nil {
		return session
	}
	r.admitTheNext(session)
	if r.next == nil {
		return session
	}
	r.open[responseID], r.next = r.next, nil
	return r.open[responseID]
}

func (r *childResponses) done(session context.Context, responseID string) {
	if r == nil {
		return
	}
	auth.EndChildCall(r.open[responseID])
	delete(r.open, responseID)
	r.admitTheNext(session)
}

func (r *childResponses) admitTheNext(session context.Context) {
	if r.next != nil || r.refused != nil || r.ended {
		return
	}
	next, errRefused := r.manager.AdmitChildsNextCall(session, "codex")
	if errRefused != nil {
		r.refused = errRefused
		return
	}
	r.next = next
}

func (r *childResponses) refusal() error {
	if r == nil {
		return nil
	}
	return r.refused
}

func (r *childResponses) end() {
	if r == nil {
		return
	}
	r.ended = true
	auth.EndChildCall(r.next)
	for _, call := range r.open {
		auth.EndChildCall(call)
	}
	r.next = nil
	clear(r.open)
}

func refuseTheNextResponse(downstream *websocket.Conn, errRefused error) error {
	if frame, isARefusal := auth.GatewayRefusalFrame(errRefused); isARefusal {
		if errWrite := downstream.WriteMessage(websocket.TextMessage, frame); errWrite != nil {
			return errWrite
		}
	}
	return &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: "the thread's key is refused"}
}

func (h *Handler) endMediaOfARefusedChild(media mediaRelaySession, responses *callUsage) {
	const reason = "child_key_refused"
	if media != nil {
		if errClose := media.CloseWithReason(reason); errClose != nil {
			log.WithError(errClose).Debug("codex live media: close the session of a refused child key")
		}
	}
	responses.end()
	h.sessions.completeUnlessJoined(responses, reason)
}
