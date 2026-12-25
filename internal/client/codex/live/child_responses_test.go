package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type childWithRoomFor struct {
	mu                       sync.Mutex
	calls, admitted, running int
	denial                   *auth.ChildKeyDenied
}

func (b *childWithRoomFor) AdmitChild(context.Context, string, string, []string, time.Time) (func(), *auth.ChildKeyDenied) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.admitted == b.calls {
		return nil, b.denial
	}
	b.admitted++
	b.running++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.running--
	}, nil
}

func (b *childWithRoomFor) want(t *testing.T, when string, admitted, running int) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.admitted != admitted || b.running != running {
		t.Errorf("%s: %d calls admitted and %d under way, want %d and %d", when, b.admitted, b.running, admitted, running)
	}
}

func asAChild(c *gin.Context) {
	ctx, call := auth.WithChildCall(c.Request.Context(), "child-1")
	defer call.End()
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

type realtimeOfAChild struct {
	client      *websocket.Conn
	handler     *Handler
	asked, left chan struct{}
	login       *auth.Auth
}

func openRealtimeOfAChild(t *testing.T, path string, budget *childWithRoomFor, prepare func(*realtimeOfAChild)) *realtimeOfAChild {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := &realtimeOfAChild{asked: make(chan struct{}, 8), left: make(chan struct{})}
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		connection, errUpgrade := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if errUpgrade != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		for _, response := range [][]string{{realtimeResponseCreated, realtimeResponseDone}, {realtimeSecondCreated, realtimeSecondDone}} {
			if _, _, errRead := connection.ReadMessage(); errRead != nil {
				return
			}
			r.asked <- struct{}{}
			for _, frame := range response {
				_ = connection.WriteMessage(websocket.TextMessage, []byte(frame))
			}
		}
		_, _, _ = connection.ReadMessage()
	}))
	t.Cleanup(upstream.Close)
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&captureExecutor{})
	r.login = &auth.Auth{ID: "a-login", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-token"}}
	registerCredential(t, manager, r.login)
	manager.SetChildBudget(budget)
	r.handler = NewHandler(manager, nil)
	r.handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http") + "/v1"
	if prepare != nil {
		prepare(r)
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		defer close(r.left)
		c.Next()
	}, asAChild)
	router.GET("/v1/realtime", r.handler.HandleRealtimeWebsocket)
	router.GET("/v1/live/:call_id", r.handler.HandleSideband)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+path, nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() { _ = client.Close() })
	if errDeadline := client.SetReadDeadline(time.Now().Add(20 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	r.client = client
	return r
}

func (r *realtimeOfAChild) wantAResponse(t *testing.T) {
	t.Helper()
	if errWrite := r.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)); errWrite != nil {
		t.Fatal(errWrite)
	}
	for _, want := range []string{"response.created", "response.done"} {
		if event := r.next(t); event.Get("type").String() != want {
			t.Fatalf("%s, want %s", event.Raw, want)
		}
	}
}

func (r *realtimeOfAChild) next(t *testing.T) ojson.Result {
	t.Helper()
	_, event, errRead := r.client.ReadMessage()
	if errRead != nil {
		t.Fatal(errRead)
	}
	return ojson.ParseBytes(event)
}

func (r *realtimeOfAChild) wantRefusedAndClosed(t *testing.T, code string) {
	t.Helper()
	if frame := r.next(t); frame.Get("type").String() != "error" || frame.Get("error.code").String() != code || frame.Get("error.message").String() == "" {
		t.Errorf("the refusal: %s", frame.Raw)
	}
	if _, _, errRead := r.client.ReadMessage(); !websocket.IsCloseError(errRead, websocket.ClosePolicyViolation) {
		t.Errorf("after the refusal: %v", errRead)
	}
	<-r.left
}

func TestAnOpenRealtimeConnectionEndsWhenItsChildMayNotGoOn(t *testing.T) {
	for _, denial := range []*auth.ChildKeyDenied{auth.NewChildKeySpent(3, 2, false), auth.NewChildKeyEnded(), auth.NewChildKeyUnknown()} {
		t.Run(denial.ErrorCode(), func(t *testing.T) {
			budget := &childWithRoomFor{calls: 2, denial: denial}
			r := openRealtimeOfAChild(t, "/v1/realtime?model=gpt-realtime", budget, nil)
			budget.want(t, "connected", 1, 1)
			r.wantAResponse(t)
			r.wantAResponse(t)
			r.wantRefusedAndClosed(t, denial.ErrorCode())
			if len(r.asked) != 2 {
				t.Errorf("%d responses asked of the provider, want 2", len(r.asked))
			}
			budget.want(t, "closed", 2, 0)
		})
	}
}

func TestAnOpenSidebandEndsWhenItsChildMayNotGoOn(t *testing.T) {
	budget := &childWithRoomFor{calls: 1, denial: auth.NewChildKeySpent(3, 2, false)}
	r := openRealtimeOfAChild(t, "/v1/live/call-1", budget, func(r *realtimeOfAChild) {
		ctx, call := auth.WithChildCall(context.Background(), "child-1")
		call.End()
		responses := newCallUsage(ctx, defaultLiveModel, r.login).heldToTheChildsCap(r.handler.authManager)
		r.handler.sessions.put("call-1", liveSession{authID: r.login.ID, model: defaultLiveModel, usage: responses})
	})
	r.wantAResponse(t)
	r.wantRefusedAndClosed(t, "child_key_spent")
	budget.want(t, "closed", 1, 0)
}

func TestResponsesAtOnceAreACallEach(t *testing.T) {
	budget := &childWithRoomFor{calls: 3, denial: auth.NewChildKeySpent(3, 2, false)}
	manager := auth.NewManager(nil, nil, nil)
	manager.SetChildBudget(budget)
	ctx, _ := auth.WithChildCall(t.Context(), "child-1")
	responses := newCallUsage(ctx, defaultLiveModel, &auth.Auth{ID: "a-login"}).heldToTheChildsCap(manager)
	for _, step := range []struct {
		event             string
		admitted, running int
		refused           bool
	}{
		{realtimeSessionCreated, 0, 0, false},
		{realtimeResponseCreated, 1, 1, false},
		{realtimeSecondCreated, 2, 2, false},
		{realtimeResponseDone, 3, 2, false},
		{realtimeResponseDone, 3, 2, false},
		{realtimeSecondDone, 3, 1, false},
		{`{"type":"response.done","response":{"id":"r3","status":"completed"}}`, 3, 0, true},
		{realtimeSecondDone, 3, 0, true},
	} {
		errRefused := responses.observe([]byte(step.event))
		if (errRefused != nil) != step.refused {
			t.Errorf("%s: %v", step.event, errRefused)
		}
		budget.want(t, step.event, step.admitted, step.running)
	}
}

func TestASessionThatEndsHoldsNoCall(t *testing.T) {
	budget := &childWithRoomFor{calls: 9}
	manager := auth.NewManager(nil, nil, nil)
	manager.SetChildBudget(budget)
	ctx, _ := auth.WithChildCall(t.Context(), "child-1")
	responses := newCallUsage(ctx, defaultLiveModel, &auth.Auth{ID: "a-login"}).heldToTheChildsCap(manager)
	for _, event := range []string{realtimeResponseCreated, realtimeSecondCreated, realtimeResponseDone} {
		_ = responses.observe([]byte(event))
	}
	budget.want(t, "one response is open and the next may come", 3, 2)
	responses.end()
	budget.want(t, "ended", 3, 0)
	_ = responses.observe([]byte(`{"type":"response.done","response":{"id":"r3","status":"completed"}}`))
	budget.want(t, "an event after the end", 3, 0)
}

func TestMediaOfARefusedChildIsClosed(t *testing.T) {
	budget := &childWithRoomFor{calls: 2, denial: auth.NewChildKeySpent(3, 2, false)}
	handler, media, observe := mediaOfAChild(t, budget)
	budget.want(t, "the call is made", 1, 0)

	observe([]byte(realtimeResponseCreated))
	budget.want(t, "the first response", 2, 1)
	if media.closed.Load() {
		t.Error("closed during a response the cap has room for")
	}
	observe([]byte(realtimeResponseDone))
	wantTheMediaGone(t, handler, media)
	budget.want(t, "refused", 2, 0)
}

func TestMediaClosedDuringAResponseHoldsNoCall(t *testing.T) {
	budget := &childWithRoomFor{calls: 2, denial: auth.NewChildKeySpent(3, 2, false)}
	handler, media, observe := mediaOfAChild(t, budget)
	observe([]byte(realtimeResponseCreated))
	observe([]byte(realtimeSecondCreated))
	wantTheMediaGone(t, handler, media)
	budget.want(t, "refused during a response", 2, 0)
}

func TestARefusedChildsSidebandIsLeftToSayWhy(t *testing.T) {
	budget := &childWithRoomFor{calls: 1, denial: auth.NewChildKeySpent(3, 2, false)}
	handler, media, observe := mediaOfAChild(t, budget)
	if _, claim := handler.sessions.claim(childsCall); claim != sessionClaimAcquired {
		t.Fatalf("claim: %v", claim)
	}
	observe([]byte(realtimeResponseCreated))
	eventually(t, "the media goes on past the cap", media.closed.Load)
	if _, stored := handler.sessions.peek(childsCall); !stored {
		t.Error("the session went before its sideband said why")
	}
}

const childsCall = "call-123"

func mediaOfAChild(t *testing.T, budget *childWithRoomFor) (*Handler, *fakeMediaSession, func(event []byte)) {
	t.Helper()
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&captureExecutor{statusCode: http.StatusCreated, responseBody: io.NopCloser(strings.NewReader("v=0\r\no=upstream-answer\r\n"))})
	registerCredential(t, manager, &auth.Auth{ID: "a-login", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "test-token"}})
	manager.SetChildBudget(budget)
	handler := NewHandler(manager, nil)
	media := &fakeMediaSession{downstreamSDP: "v=0\r\no=downstream-answer\r\n"}
	relay := &fakeMediaRelay{upstreamOffer: "v=0\r\no=gateway-offer\r\n", session: media}
	handler.mediaRelay = relay
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("userApiKey", usagetest.ClientKey) }, asAChild)
	router.POST("/v1/live", handler.Handle)
	const boundary = "child-boundary"
	request := httptest.NewRequest(http.MethodPost, "/v1/live", strings.NewReader(multipartBody(boundary, "v=0\r\no=desktop-offer\r\n", `{"model":"gpt-live-1-codex"}`)))
	request.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	router.ServeHTTP(httptest.NewRecorder(), request)
	if _, stored := handler.sessions.peek(childsCall); !stored {
		t.Fatal("the call isn't stored")
	}
	return handler, media, relay.route.observeUpstream
}

func wantTheMediaGone(t *testing.T, handler *Handler, media *fakeMediaSession) {
	t.Helper()
	eventually(t, "the media or its session goes on past the cap", func() bool {
		_, stored := handler.sessions.peek(childsCall)
		return !stored && media.closed.Load()
	})
}

func eventually(t *testing.T, otherwise string, reached func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !reached(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(otherwise)
		}
	}
}

func TestASidebandThatNeverOpensLeavesNoCallBehind(t *testing.T) {
	budget := &childWithRoomFor{calls: 2, denial: auth.NewChildKeySpent(3, 2, false)}
	r := openRealtimeOfAChild(t, "/v1/live/call-1", budget, func(r *realtimeOfAChild) {
		ctx, call := auth.WithChildCall(context.Background(), "child-1")
		call.End()
		responses := newCallUsage(ctx, defaultLiveModel, r.login).heldToTheChildsCap(r.handler.authManager)
		r.handler.sessions.put("call-1", liveSession{authID: r.login.ID, model: defaultLiveModel, usage: responses})
		router := gin.New()
		router.Use(asAChild)
		router.GET("/v1/live/:call_id", r.handler.HandleSideband)
		withoutItsVersion := httptest.NewRequest(http.MethodGet, "/v1/live/call-1", nil)
		withoutItsVersion.Header.Set("Connection", "Upgrade")
		withoutItsVersion.Header.Set("Upgrade", "websocket")
		answer := httptest.NewRecorder()
		router.ServeHTTP(answer, withoutItsVersion)
		if answer.Code != http.StatusBadRequest {
			t.Fatalf("the upgrade: %d %s", answer.Code, answer.Body)
		}
		budget.want(t, "the upgrade failed", 1, 0)
	})
	budget.want(t, "connected again", 2, 1)
	r.wantAResponse(t)
	r.wantRefusedAndClosed(t, "child_key_spent")
	budget.want(t, "closed", 2, 0)
}

func TestASidebandThatJoinsWhileItsChildIsRefusedKeepsTheSession(t *testing.T) {
	store, usage := newSessionStore(), &callUsage{}
	first := store.put("call-1", liveSession{usage: usage})
	second := store.put("call-2", liveSession{usage: usage})
	joinTheOther := func(other liveSession) func() error {
		return func() error {
			if other.resources.closed {
				return nil
			}
			if _, claim := store.claim(other.callID); claim == sessionClaimAcquired {
				other.resources.add(func() error {
					t.Error("the sideband that joined was closed")
					return nil
				})
			}
			return nil
		}
	}
	first.resources.add(joinTheOther(second))
	second.resources.add(joinTheOther(first))
	store.completeUnlessJoined(usage, "child_key_refused")
	if !first.resources.closed || !second.resources.closed {
		t.Error("a session nobody joined goes on")
	}
}
