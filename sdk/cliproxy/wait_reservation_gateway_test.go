package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

type waitingGateway struct {
	*enforcedGateway
	armed         atomic.Bool
	attempts      atomic.Int64
	refuse, serve func()
}

func startWaitingGateway(t *testing.T, first int64) *waitingGateway {
	t.Helper()
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("the local gateway needs SSL_CERT_FILE to trust its fake upstream")
	}
	fake := fakeProvidersBehindAProxy(t)
	fake.noFreeReset.Store(true)
	fake.claudeUsed.Store(percentUsedWithAFullPot)
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	g := &waitingGateway{enforcedGateway: &enforcedGateway{fake: fake, files: files, upstream: upstream}}
	refuse, serve := make(chan struct{}), make(chan struct{})
	g.refuse = sync.OnceFunc(func() { close(refuse) })
	g.serve = sync.OnceFunc(func() { close(serve) })
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || !g.armed.Load() {
			fake.answer(w, r)
			return
		}
		fake.claudeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if g.attempts.Add(1) <= first {
			<-refuse
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"try again"}}`)
			return
		}
		<-serve
		_, _ = io.WriteString(w, claudeAnswer)
	}
	g.configure(t, "on", "limited"+mayHaveChildren)
	files.edit(t, noRoutes, "model-routing: {enabled: true, routes: [{model: claude-opus-5-5}]}\n"+liveRetry)
	g.gateway = files.start(t)
	t.Cleanup(g.serve)
	t.Cleanup(g.refuse)
	g.untilItWatchesAndKnows(percentUsedWithAFullPot)
	eventually(t, "the shared pot opens", func() bool { return g.left() > 0 }, g.log.String)
	return g
}

func (g *waitingGateway) left() float64 {
	return g.provider("claude").Get("pot.usd").Float()
}

func (g *waitingGateway) launch(key string, count int, answers chan<- string) {
	for range count {
		go func() {
			status, body := g.call(http.MethodPost, "/v1/messages", key, claudeCall, nil)
			if status == http.StatusOK && strings.Contains(body, "hello") {
				answers <- "served"
			} else if status == http.StatusTooManyRequests && ojson.Get(body, "error.code").String() == "child_key_spent" {
				answers <- "spent"
			} else {
				answers <- fmt.Sprintf("%d %s", status, body)
			}
		}()
	}
}

func (g *waitingGateway) expect(answers <-chan string, count int, want string) {
	g.t.Helper()
	deadline := time.After(20 * time.Second)
	for range count {
		select {
		case got := <-answers:
			if got != want {
				g.t.Fatalf("want %s, got %s", want, got)
			}
		case <-deadline:
			g.t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func TestSleepingCallsGiveBackTheirReservationsUntilTheyWake(t *testing.T) {
	t.Parallel()
	const waiting = 3
	g := startWaitingGateway(t, waiting)
	warm := int(g.left()/enforcedUSDPerCall) - waiting + 1
	g.spend("agent", warm)
	eventually(t, "room for exactly three calls", func() bool {
		left := g.left()
		return left > (waiting-1)*enforcedUSDPerCall && left <= waiting*enforcedUSDPerCall
	}, func() string { return g.provider("claude").Raw })
	before := g.left()
	answers := make(chan string, waiting+1)
	g.armed.Store(true)
	g.launch("client-agent", waiting, answers)
	eventually(t, "all three calls hold their estimates", func() bool {
		return g.attempts.Load() == waiting && g.left() == 0
	}, g.log.String)
	g.refuse()
	eventually(t, "the three calls are waiting", func() bool {
		return g.left() >= before-1 || g.attempts.Load() > waiting
	}, g.log.String)
	if left := g.left(); left < before-1 {
		t.Fatalf("the waiters kept their reservations, have %.2f of %.2f", left, before)
	}
	g.launch("client-agent", 1, answers)
	eventually(t, "all four were admitted and woke up", func() bool {
		return g.attempts.Load() == 2*waiting+1 && g.left() == 0
	}, g.log.String)
	if g.used("agent").Get("last_refused").Raw != "[]" {
		t.Fatal("a wait recorded a refusal")
	}
	g.refusal("pace")
	g.serve()
	g.expect(answers, waiting+1, "served")
	want := float64((warm + waiting + 1) * enforcedUSDPerCall)
	eventually(t, "every success is booked once", func() bool {
		return g.used("agent").Get("today.usd").Float() == want
	}, func() string { return g.used("agent").Raw })
	agent := g.used("agent")
	if agent.Get("refused.pace").Int() != 1 || agent.Get("last_refused.#").Int() != 1 || agent.Get("last_refused.0.reason").String() != "pace" {
		t.Errorf("refusals %s %s", agent.Get("refused").Raw, agent.Get("last_refused").Raw)
	}
	t.Logf("%d waiters, one competitor served, next refused, %.2f booked once", waiting, want)
	g.checkLog()
}

func TestSleepingChildKeepsItsCapButGivesBackItsParentsReservation(t *testing.T) {
	t.Parallel()
	g := startWaitingGateway(t, 1)
	full := g.left()
	g.spend("agent", 1)
	eventually(t, "the parent has a known call cost", func() bool { return g.left() < full-enforcedUSDPerCall+1 })
	before := g.left()
	key := g.keyOfChild("child-1", fmt.Sprint(enforcedUSDPerCall))
	answers := make(chan string, 20)
	g.armed.Store(true)
	g.launch(key, 1, answers)
	eventually(t, "the child holds its parent's estimate", func() bool {
		return g.attempts.Load() == 1 && g.left() < before-enforcedUSDPerCall+1
	}, g.log.String)
	g.refuse()
	eventually(t, "the child frees its parent's estimate while waiting", func() bool {
		return g.left() >= before-1 || g.attempts.Load() > 1
	}, g.log.String)
	if g.attempts.Load() != 1 {
		t.Fatal("the child kept its parent's reservation through the wait")
	}
	g.launch(key, 19, answers)
	g.expect(answers, 19, "spent")
	if left := g.left(); left < before-1 || g.attempts.Load() != 1 {
		t.Errorf("during the wait got %.2f of %.2f and %d upstream attempts", left, before, g.attempts.Load())
	}
	eventually(t, "only one child call resumes and reserves again", func() bool {
		return g.attempts.Load() == 2 && g.left() < before-enforcedUSDPerCall+1
	}, g.log.String)
	g.serve()
	g.expect(answers, 1, "served")
	eventually(t, "one child call booked once", func() bool {
		return g.child("child-1").Get("used_usd").Float() == enforcedUSDPerCall && g.used("agent").Get("today.usd").Float() == 2*enforcedUSDPerCall
	})
	if child, parent := g.child("child-1"), g.used("agent"); child.Get("refused").Int() != 19 || parent.Get("last_refused").Raw != "[]" || parent.Get("refused.pace").Int() != 0 {
		t.Errorf("child refusals %d, parent refusals %s", child.Get("refused").Int(), parent.Get("refused").Raw)
	}
	g.checkLog()
}
