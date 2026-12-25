package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func useIsReported(call context.Context) (reported bool) {
	cliproxyauth.WhenUseIsReported(call, func() { reported = true })
	return reported
}

type followedTurns struct {
	told []string
	runs []context.Context
}

func (f *followedTurns) Started(connection context.Context) context.Context {
	f.told = append(f.told, "started")
	if len(f.runs) > 1 && useIsReported(f.runs[len(f.runs)-1]) {
		f.told = append(f.told, "with the last one's use already reported")
	}
	turn, _ := cliproxyauth.WithChildCall(connection, "child-1")
	f.runs = append(f.runs, turn)
	return turn
}

func (f *followedTurns) Ended() {
	f.told = append(f.told, "ended")
	if !useIsReported(f.runs[len(f.runs)-1]) {
		f.told = append(f.told, "before its use was reported")
	}
}

func (f *followedTurns) SteerAccepted() { f.told = append(f.told, "steer accepted") }

func (f *followedTurns) SteerFailed(afterItWasAccepted bool) {
	if afterItWasAccepted {
		f.told = append(f.told, "accepted steer failed")
	} else {
		f.told = append(f.told, "steer failed")
	}
}

func (f *followedTurns) Sent()         {}
func (f *followedTurns) AnsweredHere() {}
func (f *followedTurns) Refused()      {}

func TestEveryResponseOfAConnectionReportsToItsOwnCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for _, answer := range [][]string{
			{`{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.completed","response":{"id":"r1","output":[]}}`},
			{`{"type":"response.created","response":{"id":"r2"}}`, `{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r2"}}`, `{"type":"response.steer.accepted","steer":{"id":"s2","previous_response_id":"r2"}}`, `{"type":"response.steer.failed","steer":{"id":"s2","previous_response_id":"r2"}}`, `{"type":"response.steer.failed","steer":{"id":"s3","previous_response_id":"r2"}}`, `{"type":"response.created","response":{"id":"r3","previous_response_id":"r2"}}`, `{"type":"response.completed","response":{"id":"r3","output":[]}}`},
		} {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
			for _, frame := range answer {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
			}
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	turns, input := &followedTurns{}, make(chan core.WebsocketInput, 1)
	ctx, cancel := context.WithCancel(core.WithWebsocketTurns(core.WithWebsocketInput(core.WithDownstreamWebsocket(t.Context()), input), turns))
	defer cancel()
	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	login := &cliproxyauth.Auth{ID: "a-login", Provider: "codex", Attributes: map[string]string{"api_key": "made-up", "base_url": server.URL, "websockets": "true"}}
	create := []byte(`{"type":"response.create","model":"gpt-6-astra","input":[{"role":"user","content":"go on"}]}`)
	result, err := exec.ExecuteStream(ctx, login, core.Request{Model: "gpt-6-astra", Payload: create}, core.Options{
		SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: "a-childs-connection"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil && ctx.Err() == nil {
			t.Fatal(chunk.Err)
		}
		if !strings.Contains(string(chunk.Payload), "response.completed") {
			continue
		}
		if strings.Contains(string(chunk.Payload), `"r1"`) {
			input <- core.WebsocketInput{Payload: create}
		} else {
			cancel()
		}
	}
	if told, want := strings.Join(turns.told, ", "), "started, ended, started, steer accepted, steer accepted, accepted steer failed, steer failed, started, ended"; told != want {
		t.Errorf("told: %s\nwant: %s", told, want)
	}
	for number, turn := range turns.runs[1:] {
		if !useIsReported(turn) {
			t.Errorf("the use of response %d is never reported", number+2)
		}
	}
}

func TestACallThatFallsBackToHTTPIsReportedOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"))
	}))
	defer server.Close()
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	login := &cliproxyauth.Auth{ID: "a-login", Provider: "codex", Attributes: map[string]string{"api_key": "made-up", "base_url": server.URL, "websockets": "true"}}
	request := core.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","input":[{"role":"user","content":"hello"}]}`)}
	opts := core.Options{SourceFormat: sdktranslator.FromString("codex")}

	t.Run("whole", func(t *testing.T) {
		ctx, _ := cliproxyauth.WithChildCall(t.Context(), "child-1")
		if _, err := exec.Execute(ctx, login, request, opts); err != nil {
			t.Fatal(err)
		}
		if !useIsReported(ctx) {
			t.Error("a report stays open after the call")
		}
	})
	t.Run("stream", func(t *testing.T) {
		ctx, _ := cliproxyauth.WithChildCall(t.Context(), "child-1")
		result, err := exec.ExecuteStream(ctx, login, request, opts)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		if !useIsReported(ctx) {
			t.Error("a report stays open after the call")
		}
	})
}
