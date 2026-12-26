package openai

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type turnCap struct {
	mu       sync.Mutex
	spent    bool
	asked    int
	underWay int
}

func (c *turnCap) AdmitChild(context.Context, string, string, []string, time.Time) (func(), *coreauth.ChildKeyDenied) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if c.spent {
		return nil, coreauth.NewChildKeySpent(3, 2, false)
	}
	c.underWay++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.underWay--
	}, nil
}

func (c *turnCap) setSpent(spent bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spent = spent
}

func (c *turnCap) state() (asked, underWay int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked, c.underWay
}

type childAccess struct {
	mu     sync.Mutex
	denied *coreauth.ChildKeyDenied
}

func (a *childAccess) Identifier() string { return "made-up" }

func (a *childAccess) Authenticate(context.Context, *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.denied != nil {
		return nil, &sdkaccess.AuthError{Code: sdkaccess.AuthErrorCodeDenied, Message: a.denied.Error(), StatusCode: a.denied.StatusCode(), Cause: a.denied}
	}
	return &sdkaccess.Result{Provider: "made-up", Principal: "the-parent"}, nil
}

func (a *childAccess) refuseWith(denied *coreauth.ChildKeyDenied) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.denied = denied
}

func gatewayOfAChild(t *testing.T, steering bool, child *turnCap, access *childAccess, logins ...string) *steeredGateway {
	t.Helper()
	return steeredGatewayOf(t, func(h *OpenAIResponsesAPIHandler) {
		h.Cfg.CodexResponseSteering = steering
		h.AuthManager.SetChildBudget(child)
		h.AccessManager = sdkaccess.NewManager()
		h.AccessManager.SetProviders([]sdkaccess.Provider{access})
		settleParent := h.SettleBudgetKey
		h.SettleBudgetKey = func(ctx context.Context, principal string, header http.Header, frame []byte) (context.Context, error) {
			ctx, err := settleParent(ctx, principal, header, frame)
			ctx, _ = coreauth.WithChildCall(ctx, "child-1")
			return ctx, err
		}
	}, logins...)
}

func (g *steeredGateway) sendRaw(conn *websocket.Conn, frame string) {
	g.t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		g.t.Fatal(err)
	}
}

func (g *steeredGateway) wantNext(conn *websocket.Conn, eventType string) {
	g.t.Helper()
	if frame := g.next(conn); frame.Get("type").String() != eventType {
		g.t.Fatalf("want %s, got %s", eventType, frame.Raw)
	}
}

func TestEveryTurnOfAChildsConnectionIsHeldToItsCap(t *testing.T) {
	for _, steering := range []bool{true, false} {
		child, access := &turnCap{}, &childAccess{}
		g := gatewayOfAChild(t, steering, child, access, "steered-child")
		conn := g.connect()
		for turn := 1; turn <= 2; turn++ {
			g.wantTurn(conn, "main")
			if asked, underWay := child.state(); asked != turn || underWay != 0 {
				t.Errorf("steering %t, after turn %d: asked %d times, %d under way", steering, turn, asked, underWay)
			}
		}
		child.setSpent(true)
		parentAsked, _ := g.budget.state()
		for range 2 {
			g.send(conn, "main")
			if frame := g.next(conn); frame.Get("status").Int() != http.StatusTooManyRequests || frame.Get("error.code").String() != "child_key_spent" || frame.Get("error.type").String() != "usage_limit_reached" {
				t.Errorf("steering %t, a turn past the cap: %s", steering, frame.Raw)
			}
			if !steering {
				conn = g.connect()
			}
		}
		if now, _ := g.budget.state(); now != parentAsked {
			t.Errorf("steering %t: the parent's budget was asked for a refused turn: %q, then %q", steering, parentAsked, now)
		}
		for _, denied := range []*coreauth.ChildKeyDenied{coreauth.NewChildKeyEnded(), coreauth.NewChildKeyUnknown()} {
			access.refuseWith(denied)
			g.send(conn, "main")
			if frame := g.next(conn); frame.Get("status").Int() != http.StatusUnauthorized || frame.Get("error.code").String() != denied.ErrorCode() {
				t.Errorf("steering %t, %s: %s", steering, denied.ErrorCode(), frame.Raw)
			}
		}
		access.refuseWith(nil)
		child.setSpent(false)
		g.wantTurn(conn, "main")
		if sent := g.sentWith(); sent != "steered-child steered-child steered-child" {
			t.Errorf("steering %t, turns sent upstream: %s", steering, sent)
		}
	}
}

func TestOnlyARealErrorOnAChildsSteeredConnectionWritesAnErrorLog(t *testing.T) {
	for name, test := range map[string]struct {
		fromTheProvider string
		logs            int
	}{
		"refused turns alone":                          {"", 0},
		"refused turns and an error of the provider's": {`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"child_key_spent","message":"a provider's own words"}}`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			child, access := &turnCap{}, &childAccess{}
			g := gatewayOfAChild(t, true, child, access, "steered-child-logs")
			g.refuse = map[int]string{2: test.fromTheProvider}
			conn := g.connect()
			g.wantTurn(conn, "main")
			create := `{"type":"response.create","model":"` + steeredModel + `","input":[]}`
			wantRefused := func(frame, code string) {
				t.Helper()
				g.sendRaw(conn, frame)
				if answer := g.next(conn); answer.Get("error.code").String() != code {
					t.Fatalf("want %s, got %s", code, answer.Raw)
				}
			}
			child.setSpent(true)
			for range 2 {
				wantRefused(create, "child_key_spent")
				wantRefused(`{"type":"response.steer","previous_response_id":"r1","input":[]}`, "child_key_spent")
			}
			for _, denied := range []*coreauth.ChildKeyDenied{coreauth.NewChildKeyEnded(), coreauth.NewChildKeyUnknown()} {
				access.refuseWith(denied)
				wantRefused(create, denied.ErrorCode())
			}
			access.refuseWith(nil)
			child.setSpent(false)
			if test.fromTheProvider == "" {
				g.wantTurn(conn, "main")
			} else {
				g.sendRaw(conn, create)
				if answer := g.next(conn); answer.Get("type").String() != "error" {
					t.Fatalf("the provider's error: %s", answer.Raw)
				}
			}
			_ = conn.Close()
			g.handlers.Wait()
			if logs, err := filepath.Glob(filepath.Join(g.logs, "error-*.log")); err != nil || len(logs) != test.logs {
				t.Errorf("%d error logs, want %d: %v", len(logs), test.logs, err)
			}
		})
	}
}
