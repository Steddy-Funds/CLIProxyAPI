package live

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const observedEventMaxSize = 4 << 20

var (
	responseCreatedMarker = []byte(`"response.created"`)
	responseDoneMarker    = []byte(`"response.done"`)

	errRealtimeResponseCutOff = errors.New("codex realtime: session ended before response.done")
	errRealtimeNotRelayed     = errors.New("codex realtime: session ended before it was relayed")
)

type callUsage struct {
	ctx      context.Context
	model    string
	selected *auth.Auth

	mu       sync.Mutex
	open     map[string]*helps.UsageReporter
	recorded map[string]struct{}
	ended    bool
	calls    *childResponses
}

func newCallUsage(ctx context.Context, model string, selected *auth.Auth) *callUsage {
	return &callUsage{
		ctx:      ctx,
		model:    model,
		selected: selected,
		open:     make(map[string]*helps.UsageReporter),
		recorded: make(map[string]struct{}),
	}
}

func detachedUsageContext(ctx context.Context, c *gin.Context) context.Context {
	ginContextOutlivingRequest := c.Copy()
	return context.WithValue(context.WithoutCancel(ctx), "gin", ginContextOutlivingRequest)
}

func (u *callUsage) observe(event []byte) (refused error) {
	if u == nil || (!bytes.Contains(event, responseDoneMarker) && !bytes.Contains(event, responseCreatedMarker)) {
		return nil
	}
	event = bytes.Clone(event)
	root := ojson.ParseBytes(event)
	eventType := root.Get("type").String()
	if eventType != "response.created" && eventType != "response.done" {
		return nil
	}
	responseID := root.Get("response.id").String()

	u.mu.Lock()
	defer u.mu.Unlock()
	if _, done := u.recorded[responseID]; done && responseID != "" {
		return u.calls.refusal()
	}
	reporter := u.open[responseID]
	if eventType == "response.created" {
		if reporter == nil && !u.ended {
			u.open[responseID] = helps.NewUsageReporter(u.calls.started(u.ctx, responseID), "codex", u.model, u.selected)
		}
		return u.calls.refusal()
	}
	if reporter == nil {
		reporter = helps.NewUsageReporter(u.calls.started(u.ctx, responseID), "codex", u.model, u.selected)
	}
	delete(u.open, responseID)
	u.recorded[responseID] = struct{}{}

	detail, _ := helps.ParseCodexUsage(event)
	if root.Get("response.status").String() == "failed" {
		reporter.PublishFailureWithDetail(u.ctx, detail, realtimeResponseError(root))
	} else {
		reporter.Publish(u.ctx, detail)
	}
	u.calls.done(u.ctx, responseID)
	return u.calls.refusal()
}

func (u *callUsage) end() bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ended = true
	for responseID, reporter := range u.open {
		reporter.PublishFailure(u.ctx, errRealtimeResponseCutOff)
		delete(u.open, responseID)
		u.recorded[responseID] = struct{}{}
	}
	u.calls.end()
	return len(u.recorded) > 0
}

func realtimeResponseError(event ojson.Result) error {
	if message := strings.TrimSpace(event.Get("response.status_details.error.message").String()); message != "" {
		return errors.New(message)
	}
	return errors.New("codex realtime: response failed")
}

func publishSessionWithoutResponse(ctx context.Context, reporter *helps.UsageReporter, errRelay error) {
	if errRelay != nil && !isNormalWebsocketClose(errRelay) {
		reporter.PublishFailure(ctx, errRelay)
		return
	}
	reporter.Publish(ctx, coreusage.Detail{})
}

type observedEvent struct {
	bytes.Buffer
	oversized bool
}

func (o *observedEvent) reset() {
	o.Reset()
	o.oversized = false
}

func (o *observedEvent) Write(chunk []byte) (int, error) {
	if o.oversized || o.Len()+len(chunk) > observedEventMaxSize {
		o.oversized = true
		o.Reset()
		return len(chunk), nil
	}
	return o.Buffer.Write(chunk)
}

func copyObservedWebsocket(destination, source *websocket.Conn, observe func([]byte) error) error {
	var event observedEvent
	for {
		messageType, reader, errReader := source.NextReader()
		if errReader != nil {
			return errReader
		}
		if messageType != websocket.TextMessage {
			if errForward := forwardWebsocketFrame(destination, messageType, reader); errForward != nil {
				return errForward
			}
			continue
		}
		event.reset()
		observed := io.TeeReader(reader, &event)
		errForward := forwardWebsocketFrame(destination, messageType, observed)
		if errForward != nil {
			readRestForUsage(observed)
		}
		errRefused := observe(event.Bytes())
		if errForward != nil {
			return errForward
		}
		if errRefused != nil {
			return refuseTheNextResponse(destination, errRefused)
		}
	}
}

func readRestForUsage(observed io.Reader) {
	_, _ = io.Copy(io.Discard, observed)
}
