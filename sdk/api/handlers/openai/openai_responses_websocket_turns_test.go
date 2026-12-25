package openai

import (
	"strings"
	"testing"
	"time"
)

type heldTurns struct {
	*steeredGateway
	child    *turnCap
	refusals map[string]func(refused bool)
}

func forAKeyWithAndWithoutAChild(t *testing.T, steering bool, logins []string, test func(*testing.T, heldTurns)) {
	t.Helper()
	byItsBudget := func(g *steeredGateway) func(bool) {
		return func(refused bool) {
			if refused {
				g.budget.withhold(logins...)
			} else {
				g.budget.withhold()
			}
		}
	}
	t.Run("a key without a child", func(t *testing.T) {
		g := steeredGatewayOf(t, func(h *OpenAIResponsesAPIHandler) { h.Cfg.CodexResponseSteering = steering }, logins...)
		test(t, heldTurns{g, nil, map[string]func(bool){"its budget": byItsBudget(g)}})
	})
	t.Run("a child", func(t *testing.T) {
		child := &turnCap{}
		g := gatewayOfAChild(t, steering, child, &childAccess{}, logins...)
		test(t, heldTurns{g, child, map[string]func(bool){"its cap": child.setSpent, "its parent's budget": byItsBudget(g)}})
	})
}

func (h heldTurns) held() (reservations, calls int) {
	_, reservations = h.budget.state()
	if h.child == nil {
		return reservations, reservations
	}
	_, calls = h.child.state()
	return reservations, calls
}

func (h heldTurns) want(t *testing.T, when string, want int) {
	t.Helper()
	if reservations, calls := h.held(); reservations != want || calls != want {
		t.Errorf("%s: %d reservations and %d calls under way, want %d", when, reservations, calls, want)
	}
}

func (h heldTurns) waitFor(t *testing.T, when string, want int) {
	t.Helper()
	for range 2000 {
		if reservations, calls := h.held(); reservations == want && calls == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.want(t, when, want)
	t.FailNow()
}

func TestWhatAClientSendsDuringATurnNeverEndsThatTurn(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"steered-busy"}, func(t *testing.T, g heldTurns) {
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")

		for by, refuse := range g.refusals {
			refuse(true)
			g.send(conn, "main")
			g.wantNext(conn, "error")
			g.want(t, "after a turn refused by "+by, 1)
			refuse(false)
		}
		for _, wrong := range []string{"no JSON", `{"type":"made.up"}`} {
			g.sendRaw(conn, wrong)
			g.wantNext(conn, "error")
			g.want(t, "after "+wrong, 1)
		}

		g.send(conn, "main")
		g.send(conn, "main")
		g.waitFor(t, "with two turns waiting behind the first", 3)
		g.sendRaw(conn, "no JSON")
		g.wantNext(conn, "error")
		g.want(t, "after a wrong frame behind them", 3)
		for left := 2; left >= 0; left-- {
			g.finish <- struct{}{}
			g.wantNext(conn, "response.completed")
			g.want(t, "after a turn ended", left)
			if left > 0 {
				g.wantNext(conn, "response.created")
				g.want(t, "once the next one runs", left)
			}
		}
		g.wantTurn(conn, "main")
		g.want(t, "at the end", 0)
	})
}

func TestASteerIsUnderWayUntilTheResponseItLeadsToEnds(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"steered-steers"}, func(t *testing.T, g heldTurns) {
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.sendRaw(conn, `{"type":"response.steer","previous_response_id":"r1","input":[]}`)
		g.waitFor(t, "a steer during a turn", 2)
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.want(t, "the steer after its turn", 1)
		g.wantNext(conn, "response.created")
		g.want(t, "during the response it led to", 1)
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.want(t, "after that response", 0)
	})
}

func TestASteerThatFailsIsNoLongerUnderWay(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"steered-fails"}, func(t *testing.T, g heldTurns) {
		g.refuse = map[int]string{2: `{"type":"response.steer.failed","steer":{"id":"s1","previous_response_id":"r1","input":[]},"error":{"code":"response_not_found","message":"made up"}}`}
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.sendRaw(conn, `{"type":"response.steer","previous_response_id":"r1","input":[]}`)
		g.waitFor(t, "a steer during a turn", 2)
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.wantNext(conn, "response.steer.failed")
		g.want(t, "after the steer failed", 0)
	})
}

func TestATurnTheProviderRefusesIsNoLongerUnderWay(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"steered-refused"}, func(t *testing.T, g heldTurns) {
		g.refuse = map[int]string{2: `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"made up"}}`}
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.send(conn, "main")
		g.waitFor(t, "a turn sent early", 2)
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.wantNext(conn, "error")
		g.want(t, "after the provider refused it", 0)
		g.wantTurn(conn, "main")
	})
}

func TestATurnThatMovesToAnotherLoginIsStillUnderWay(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, false, []string{"moves-a", "moves-b"}, func(t *testing.T, g heldTurns) {
		conn := g.connect()
		g.wantTurn(conn, "main")
		g.refuse = map[int]string{2: `{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"made up","resets_in_seconds":600}}`}
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.want(t, "on the other login", 1)
		if sent := strings.Fields(g.sentWith()); len(sent) != 3 || sent[1] != sent[0] || sent[2] == sent[1] {
			t.Errorf("turns sent upstream: %v", sent)
		}
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.want(t, "after it", 0)
	})
}

func TestAFirstTurnThatMovesToAnotherLoginIsUnderWayOnce(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"first-moves-a", "first-moves-b"}, func(t *testing.T, g heldTurns) {
		g.refuse = map[int]string{1: `{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"made up","resets_in_seconds":600}}`}
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.want(t, "on the other login", 1)
		if sent := strings.Fields(g.sentWith()); len(sent) != 2 || sent[1] == sent[0] {
			t.Errorf("turns sent upstream: %v", sent)
		}
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		g.want(t, "after it", 0)
		g.wantTurn(conn, "main")
	})
}

func TestAConnectionThatClosesHoldsNothing(t *testing.T) {
	forAKeyWithAndWithoutAChild(t, true, []string{"steered-closes"}, func(t *testing.T, g heldTurns) {
		conn := g.connect()
		g.send(conn, "main")
		g.wantNext(conn, "response.created")
		g.send(conn, "main")
		g.sendRaw(conn, `{"type":"response.steer","previous_response_id":"r1","input":[]}`)
		g.waitFor(t, "a turn and a steer behind the first", 3)
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		g.waitFor(t, "after the client is gone", 0)
	})
}
