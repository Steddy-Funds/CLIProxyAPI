package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/usagetest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	realtimeSessionCreated  = `{"type":"session.created"}`
	realtimeResponseCreated = `{"type":"response.created","response":{"id":"r1","status":"in_progress"}}`
	realtimeResponseDone    = `{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"total_tokens":15,"input_tokens":10,"output_tokens":5,"input_token_details":{"text_tokens":6,"audio_tokens":4,"cached_tokens":3},"output_token_details":{"text_tokens":1,"audio_tokens":4}}}}`
	realtimeResponseFailed  = `{"type":"response.done","response":{"id":"r1","status":"failed","status_details":{"type":"failed","error":{"message":"boom"}},"usage":{"total_tokens":10,"input_tokens":10,"output_tokens":0}}}`
	realtimeSecondCreated   = `{"type":"response.created","response":{"id":"r2","status":"in_progress"}}`
	realtimeSecondDone      = `{"type":"response.done","response":{"id":"r2","status":"cancelled","usage":{"total_tokens":27,"input_tokens":20,"output_tokens":7}}}`
)

type realtimeUsageFixture struct {
	ledger     *usagetest.Ledger
	handler    *Handler
	downstream *httptest.Server
	finished   chan struct{}
}

func newRealtimeUsageFixture(t *testing.T, frames []string) *realtimeUsageFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if frames == nil {
			http.Error(writer, "boom", http.StatusInternalServerError)
			return
		}
		connection, errUpgrade := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade upstream websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = connection.Close() }()
		for _, frame := range frames {
			if errWrite := connection.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
				t.Errorf("write upstream frame: %v", errWrite)
			}
		}
		_, _, _ = connection.ReadMessage()
	}))
	t.Cleanup(upstream.Close)

	fixture := &realtimeUsageFixture{ledger: usagetest.NewLedger(t), finished: make(chan struct{})}
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&captureExecutor{})
	registerCredential(t, manager, &auth.Auth{
		ID: fixture.ledger.AuthID, Provider: "codex", Status: auth.StatusActive,
		Metadata: map[string]any{"access_token": "test-token"},
	})
	fixture.handler = NewHandler(manager, nil)
	fixture.handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http") + "/v1"
	router := gin.New()
	router.Use(func(c *gin.Context) {
		defer close(fixture.finished)
		c.Set("userApiKey", usagetest.ClientKey)
		c.Next()
	})
	router.GET("/v1/realtime", fixture.handler.HandleRealtimeWebsocket)
	router.GET("/v1/live/:call_id", fixture.handler.HandleSideband)
	fixture.downstream = httptest.NewServer(router)
	t.Cleanup(fixture.downstream.Close)
	return fixture
}

func (f *realtimeUsageFixture) readThenLeave(t *testing.T, path string, count int, closeProperly bool) []string {
	t.Helper()
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.downstream.URL, "http")+path, nil)
	if errDial != nil {
		<-f.finished
		return nil
	}
	var received []string
	for range count {
		_, payload, errRead := client.ReadMessage()
		if errRead != nil {
			t.Fatalf("read frame: %v", errRead)
		}
		received = append(received, string(payload))
	}
	if closeProperly {
		if errClose := client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); errClose != nil {
			t.Fatalf("close properly: %v", errClose)
		}
		<-f.finished
	}
	_ = client.Close()
	<-f.finished
	return received
}

func TestDirectRealtimeWebsocketLeavesOneRecordPerResponse(t *testing.T) {
	done := usagetest.Record{Input: 10, Output: 5}
	for _, tc := range []struct {
		name          string
		frames        []string
		closeProperly bool
		want          []usagetest.Record
	}{
		{"client leaves during a response", []string{realtimeSessionCreated, realtimeResponseCreated}, false, []usagetest.Record{{Failed: true}}},
		{"client leaves after a response", []string{realtimeResponseCreated, realtimeResponseDone}, false, []usagetest.Record{done}},
		{"client leaves during the second response", []string{realtimeResponseCreated, realtimeResponseDone, realtimeSecondCreated}, false, []usagetest.Record{done, {Failed: true}}},
		{"two responses", []string{realtimeResponseCreated, realtimeResponseDone, realtimeSecondCreated, realtimeSecondDone}, true, []usagetest.Record{done, {Input: 20, Output: 7}}},
		{"failed response", []string{realtimeResponseCreated, realtimeResponseFailed}, true, []usagetest.Record{{Failed: true, Input: 10}}},
		{"no response, dropped", []string{realtimeSessionCreated}, false, []usagetest.Record{{Failed: true}}},
		{"no response, closed properly", []string{realtimeSessionCreated}, true, []usagetest.Record{{}}},
		{"upstream refuses", nil, false, []usagetest.Record{{Failed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRealtimeUsageFixture(t, tc.frames)
			received := fixture.readThenLeave(t, "/v1/realtime?model=gpt-realtime", len(tc.frames), tc.closeProperly)
			if !slices.Equal(received, tc.frames) {
				t.Errorf("client received %q, want %q", received, tc.frames)
			}
			fixture.ledger.Expect(t, tc.want...)
			for _, record := range fixture.ledger.Records(t) {
				if record.Model != defaultLiveModel {
					t.Errorf("model = %q, want %q", record.Model, defaultLiveModel)
				}
				if record.Detail.OutputTokens == 5 && record.Detail.CachedTokens != 3 {
					t.Errorf("cached tokens = %d, want 3", record.Detail.CachedTokens)
				}
			}
		})
	}
}

func TestSidebandLeavesOneRecordPerResponse(t *testing.T) {
	for _, tc := range []struct {
		name            string
		frames          []string
		dataChannelSees []string
		want            []usagetest.Record
	}{
		{"client leaves during a response", []string{realtimeResponseCreated}, nil, []usagetest.Record{{Failed: true}}},
		{"response done", []string{realtimeResponseCreated, realtimeResponseDone}, nil, []usagetest.Record{{Input: 10, Output: 5}}},
		{"also seen on the data channel", []string{realtimeResponseCreated, realtimeResponseDone}, []string{realtimeResponseCreated, realtimeResponseDone}, []usagetest.Record{{Input: 10, Output: 5}}},
		{"no response", []string{realtimeSessionCreated}, nil, nil},
		{"upstream refuses", nil, nil, []usagetest.Record{{Failed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRealtimeUsageFixture(t, tc.frames)
			ctx, _ := fixture.ledger.Context(t)
			selected, _ := fixture.handler.authManager.GetByID(fixture.ledger.AuthID)
			responses := newCallUsage(ctx, defaultLiveModel, selected)
			fixture.handler.sessions.put("call-1", liveSession{authID: selected.ID, model: defaultLiveModel, usage: responses})
			for _, event := range tc.dataChannelSees {
				responses.observe([]byte(event))
			}
			received := fixture.readThenLeave(t, "/v1/live/call-1", len(tc.frames), false)
			if !slices.Equal(received, tc.frames) {
				t.Errorf("client received %q, want %q", received, tc.frames)
			}
			fixture.ledger.Expect(t, tc.want...)
		})
	}
}

func TestLiveCallLeavesOneRecordPerAttemptAndResponse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       io.ReadCloser
		want       usagetest.Record
	}{
		{"success", http.StatusCreated, io.NopCloser(strings.NewReader("v=0\r\no=upstream-answer\r\n")), usagetest.Record{}},
		{"upstream error", http.StatusInternalServerError, io.NopCloser(strings.NewReader(`{"error":{"message":"boom"}}`)), usagetest.Record{Failed: true}},
		{"upstream breaks off", http.StatusCreated, &errorResponseBody{payload: []byte("v=0")}, usagetest.Record{Failed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			ledger := usagetest.NewLedger(t)
			manager := auth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(&captureExecutor{statusCode: tc.statusCode, responseBody: tc.body})
			registerCredential(t, manager, &auth.Auth{
				ID: ledger.AuthID, Provider: "codex", Status: auth.StatusActive,
				Metadata: map[string]any{"access_token": "test-token"},
			})
			handler := NewHandler(manager, nil)
			relay := &fakeMediaRelay{upstreamOffer: "v=0\r\no=gateway-offer\r\n", session: &fakeMediaSession{downstreamSDP: "v=0\r\no=downstream-answer\r\n"}}
			handler.mediaRelay = relay
			router := gin.New()
			clientKey := usagetest.ClientKey
			router.Use(func(c *gin.Context) { c.Set("userApiKey", clientKey) })
			router.POST("/v1/live", handler.Handle)
			call := func(ctx context.Context) {
				const boundary = "usage-boundary"
				request := httptest.NewRequest(http.MethodPost, "/v1/live", strings.NewReader(multipartBody(boundary, "v=0\r\no=desktop-offer\r\n", `{"model":"gpt-live-1-codex"}`))).WithContext(ctx)
				request.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
				router.ServeHTTP(httptest.NewRecorder(), request)
			}
			ctx, endRequest := context.WithCancel(t.Context())
			call(ctx)
			endRequest()
			ledger.Expect(t, tc.want)
			if tc.want.Failed {
				return
			}

			observe := relay.route.observeUpstream
			clientKey = "another-client"
			router.POST("/other", func(*gin.Context) {})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/other", nil))
			observe([]byte(realtimeResponseCreated))
			observe([]byte(realtimeResponseDone))
			observe([]byte(realtimeSecondCreated))
			session, stored := handler.sessions.peek("call-123")
			if !stored {
				t.Fatal("call was not stored")
			}
			endLiveSession(session, "test_complete")
			ledger.Expect(t, tc.want, usagetest.Record{Input: 10, Output: 5}, usagetest.Record{Failed: true})
		})
	}
}

func TestObservedEventStaysBounded(t *testing.T) {
	var event observedEvent
	chunk := make([]byte, observedEventMaxSize/2+1)
	for range 3 {
		if written, errWrite := event.Write(chunk); written != len(chunk) || errWrite != nil {
			t.Fatalf("Write() = %d, %v; want the whole chunk accepted", written, errWrite)
		}
	}
	if event.Len() != 0 {
		t.Fatalf("kept %d bytes of an oversized event", event.Len())
	}
	event.reset()
	if _, _ = event.Write([]byte("next")); event.String() != "next" {
		t.Fatalf("event after reset = %q", event.String())
	}
}
