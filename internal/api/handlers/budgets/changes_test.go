package budgets

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	log "github.com/sirupsen/logrus"
)

var noon = time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC)

const fullEmail = "marker-person@example.com"

type memoryStore struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (s *memoryStore) Load(key string, into any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.values[key]
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(data, into)
}

func (s *memoryStore) Save(key string, value any, ttl time.Duration) {
	_ = s.SaveNow(context.Background(), key, value, ttl)
}

func (s *memoryStore) SaveNow(_ context.Context, key string, value any, _ time.Duration) error {
	data, errMarshal := json.Marshal(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = data
	return errMarshal
}

type server struct {
	t       *testing.T
	store   *memoryStore
	control *keybudget.Control
	feed    *keybudget.EventFeed
	engine  *gin.Engine
}

func newServer(t *testing.T) *server {
	gin.SetMode(gin.TestMode)
	cfg := config.DefaultKeyBudgetsConfig()
	cfg.Keys = []config.KeyBudgetKey{
		{Name: "production", Mode: config.KeyBudgetModeFree},
		{Name: "swarm", Mode: config.KeyBudgetModeLimited},
		{Name: "manager", Mode: config.KeyBudgetModeControl},
	}
	store := &memoryStore{values: map[string][]byte{}}
	clock := func() time.Time { return noon }
	feed := keybudget.NewEventFeed(store, clock)
	control := keybudget.NewControl(keybudget.Neighbours{Store: store, Feed: feed}, keybudget.ControlDeps{
		Levels: func() []keybudget.LoginLevels {
			return []keybudget.LoginLevels{{
				AuthID: "claude-" + fullEmail + ".json", Index: "1", Provider: "claude", Masked: "a…@example.com", ReadAt: noon,
				FreeResetsKnown: true, FreeResets: 1, FreeUntil: noon.Add(time.Hour),
			}}
		},
	})
	control.Apply(&cfg, noon)
	control.Tick(noon)
	handlers := &Changes{Control: control, Feed: feed, Now: clock, Key: func(c *gin.Context) string { return c.GetString("test-key") }}
	s := &server{t: t, store: store, control: control, feed: feed, engine: gin.New()}
	s.engine.Use(func(c *gin.Context) { c.Set("test-key", strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")) })
	handlers.Routes(s.engine.Group("/v1"))
	return s
}

func (s *server) call(key, method, path, body string) (int, string) {
	s.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, request)
	if errFlush := s.feed.Flush(s.t.Context(), noon); errFlush != nil {
		s.t.Fatal(errFlush)
	}
	return recorder.Code, recorder.Body.String()
}

func TestChangesAnswerAsTheContractSays(t *testing.T) {
	s := newServer(t)
	const nitro = `{"id":"1","op":"mode","key":"swarm","mode":"nitro","minutes":180,"reason":"r","thread":"t"}`
	const made = `{"version":1,"change":{"id":"1","op":"mode","key":"swarm","value":"nitro","until":"2026-12-25T20:00:00Z","reason":"r","thread":"t"}}`
	refused := func(code, message, bound, asked string) string {
		return `{"version":1,"error":{"code":"` + code + `","message":"` + message + `","bound":` + bound + `,"asked":` + asked + `}}`
	}
	const onlyFields = "The body must be a JSON object with the fields of one change and no others."
	for _, test := range []struct {
		name, key, body string
		status          int
		answer          string
	}{
		{"a reader", "swarm", nitro, 403, refused("not_manager", "Only a control key may change the budgets.", "null", "null")},
		{"a reader who says who it is", "swarm", `{"role":"manager","key":"manager"}`, 403, refused("not_manager", "Only a control key may change the budgets.", "null", "null")},
		{"mode", "manager", nitro, 200, made},
		{"again", "manager", nitro, 200, made},
		{"the id again", "manager", strings.Replace(nitro, "180", "90", 1), 409, refused("id_reused", "Another change has this id.", "null", "null")},
		{"limits", "manager", `{"id":"2","op":"limits","state":"off","minutes":360,"reason":"r","thread":"t"}`, 200,
			`{"version":1,"change":{"id":"2","op":"limits","value":"off","until":"2026-12-25T23:00:00Z","reason":"r","thread":"t"}}`},
		{"extra", "manager", `{"id":"3","op":"extra","usd":100,"minutes":240,"reason":"r","thread":"t"}`, 200,
			`{"version":1,"change":{"id":"3","op":"extra","value":100,"until":"2026-12-25T21:00:00Z","reason":"r","thread":"t"}}`},
		{"default", "manager", `{"id":"4","op":"mode","key":"swarm","mode":"default","reason":"r","thread":"t"}`, 200,
			`{"version":1,"change":{"id":"4","op":"mode","key":"swarm","value":"default","until":null,"reason":"r","thread":"t"}}`},
		{"too long", "manager", `{"id":"5","op":"extra","usd":1,"minutes":721,"reason":"r","thread":"t"}`, 422,
			refused("too_long", "A change may last 720 minutes at most.", "720", "721")},
		{"too much", "manager", `{"id":"6","op":"extra","usd":200.5,"minutes":60,"reason":"r","thread":"t"}`, 422,
			refused("over_daily_usd", "$200 of today's $300 is left to grant: $0 is used and $100 is granted already. The day renews at 05:00Z.", "300", "300.5")},
		{"free", "manager", `{"id":"7","op":"mode","key":"swarm","mode":"free","minutes":60,"reason":"r","thread":"t"}`, 422,
			refused("mode_not_allowed", "swarm is limited in the file. A change may set it to limited, spare, nitro, default.", "null", "null")},
		{"production", "manager", `{"id":"8","op":"mode","key":"production","mode":"spare","minutes":60,"reason":"r","thread":"t"}`, 403,
			refused("not_changeable", "Only a key that the file lists as limited or spare, and without a guarantee, can be changed.", "null", "null")},
		{"another field", "manager", `{"id":"9","op":"limits","state":"off","minutes":1,"cushion":0,"reason":"r","thread":"t"}`, 400, refused("bad_request", onlyFields, "null", "null")},
		{"half a minute", "manager", `{"id":"9","op":"limits","state":"off","minutes":0.5,"reason":"r","thread":"t"}`, 400, refused("bad_request", onlyFields, "null", "null")},
		{"no JSON", "manager", `limits off`, 400, refused("bad_request", onlyFields, "null", "null")},
		{"nothing", "manager", ``, 400, refused("bad_request", onlyFields, "null", "null")},
		{"null", "manager", `null`, 400, refused("bad_request", "id must be 1 to 200 visible ASCII characters.", "null", "null")},
		{"two", "manager", nitro + nitro, 400, refused("bad_request", "The body must be one JSON object.", "null", "null")},
		{"too large", "manager", `{"id":"` + strings.Repeat("x", 70_000) + `"}`, 400, refused("bad_request", "The body is too large.", "null", "null")},
	} {
		if status, answer := s.call(test.key, http.MethodPost, "/v1/budgets/changes", test.body); status != test.status || unescape(answer) != test.answer {
			t.Errorf("%s: %d\n got %s\nwant %s", test.name, status, answer, test.answer)
		}
	}
	s.control.Apply(nil, noon)
	if status, answer := s.call("manager", http.MethodPost, "/v1/budgets/changes", nitro); status != 503 || !strings.Contains(answer, `"not_ready"`) {
		t.Errorf("no block: %d %s", status, answer)
	}
	for _, path := range []string{"/v1/budgets/events", "/v1/budgets/forecast"} {
		if status, answer := s.call("manager", http.MethodGet, path, ""); status != 200 || answer != `{"version":1,"enabled":false}` {
			t.Errorf("%s without a block: %d %s", path, status, answer)
		}
	}
}

func unescape(text string) string { return strings.ReplaceAll(text, `\u0026`, "&") }

func TestEventsAndForecastOverHTTP(t *testing.T) {
	s := newServer(t)
	s.call("swarm", http.MethodPost, "/v1/budgets/changes", `{"thread":"mine","x":1}`)
	s.call("manager", http.MethodPost, "/v1/budgets/changes", `{"id":"1","op":"limits","state":"off","minutes":60,"reason":"r","thread":"t"}`)
	s.call("manager", http.MethodPost, "/v1/budgets/changes", `{"id":"2","op":"extra","usd":301,"minutes":60,"reason":"r","thread":"t"}`)
	var page keybudget.EventsPage
	read := func(key, query string) []keybudget.Event {
		t.Helper()
		status, answer := s.call(key, http.MethodGet, "/v1/budgets/events"+query, "")
		page = keybudget.EventsPage{}
		if errDecode := json.Unmarshal([]byte(answer), &page); errDecode != nil || status != 200 || page.Version != 1 {
			t.Fatalf("%d %s", status, answer)
		}
		return page.Events
	}
	events := read("manager", "")
	if len(events) != 3 {
		t.Fatalf("%d events: %+v", len(events), events)
	}
	first, made, over := events[0], events[1], events[2]
	if first.Kind != "change_refused" || first.Key != "swarm" || first.Reason != "not_manager" || first.Detail["thread"] != "mine" || first.Detail["bound"] != nil {
		t.Errorf("a reader's: %+v", first)
	}
	if made.Kind != "change" || made.ID != "change-1" || !made.At.Equal(noon) {
		t.Errorf("made: %+v", made)
	}
	if over.Kind != "change_refused" || over.Key != "manager" || over.Reason != "over_daily_usd" || over.Detail["bound"] != 300.0 || over.Detail["asked"] != 301.0 || over.Detail["message"] == "" {
		t.Errorf("past a bound: %+v", over)
	}
	if own := read("swarm", ""); len(own) != 1 || own[0].ID != first.ID {
		t.Errorf("a reader sees %+v", own)
	}
	if two := read("manager", "?limit=2"); len(two) != 2 {
		t.Errorf("limit: %+v", two)
	}
	if rest := read("manager", "?limit=2&after="+page.Next); len(rest) != 1 || rest[0].ID != over.ID {
		t.Errorf("after the cursor: %+v", rest)
	}
	if none := read("manager", "?after="+page.Next); len(none) != 0 {
		t.Errorf("after the end: %+v", none)
	}
	for _, path := range []string{"events?limit=0", "events?limit=501", "events?limit=x", "events?after=x", "forecast?hours=0", "forecast?hours=169", "forecast?hours=1.5"} {
		if status, answer := s.call("manager", http.MethodGet, "/v1/budgets/"+path, ""); status != 400 || !strings.Contains(answer, `"bad_request"`) {
			t.Errorf("%s: %d %s", path, status, answer)
		}
	}
	const forecast = `{"version":1,"now":"2026-12-25T17:00:00Z","hours":9,"providers":[{"provider":"claude","spare_now_usd":null,` +
		`"spare_expected_usd":null,"spare_opens_at":null,"limited_expected_usd":null,"resets_expiring":[{"login":"a…@example.com","index":"1","at":"2026-12-25T18:00:00Z"}]}]}`
	if status, answer := s.call("swarm", http.MethodGet, "/v1/budgets/forecast", ""); status != 200 || answer != forecast {
		t.Errorf("forecast: %d %s", status, answer)
	}
}

func TestNoKeyOrFullEmailLeavesInAnAnswerALogOrTheStore(t *testing.T) {
	var logged bytes.Buffer
	before, level := log.StandardLogger().Out, log.GetLevel()
	log.SetOutput(&logged)
	log.SetLevel(log.TraceLevel)
	t.Cleanup(func() { log.SetOutput(before); log.SetLevel(level) })

	const pasted = "sk-marker-pasted-by-mistake"
	s := newServer(t)
	answers := &strings.Builder{}
	send := func(key, method, path, body string) {
		_, answer := s.call(key, method, path, body)
		answers.WriteString(answer)
	}
	for _, key := range []string{"manager", "swarm"} {
		for _, body := range []string{
			`{"id":"1","op":"mode","key":"` + pasted + `","mode":"nitro","minutes":60,"reason":"r","thread":"t"}`,
			`{"id":"2","op":"mode","key":"swarm","mode":"` + pasted + `","minutes":60,"reason":"r","thread":"t"}`,
			`{"id":"3","op":"` + pasted + `","minutes":60,"reason":"r","thread":"t"}`,
			`{"id":"4","op":"limits","state":"` + pasted + `","minutes":60,"reason":"r","thread":"t"}`,
			`{"id":"5","op":"limits","state":"off","minutes":60,"reason":"r","thread":"t","` + pasted + `":1}`,
			`{"id":"6","op":"extra","usd":"` + pasted + `","minutes":60,"reason":"r","thread":"t"}`,
			pasted,
			`{"id":"7","op":"extra","usd":10,"minutes":60,"reason":"r","thread":"t"}`,
		} {
			send(key, http.MethodPost, "/v1/budgets/changes", body)
		}
		for _, path := range []string{"events", "events?after=" + pasted, "events?limit=" + pasted, "forecast", "forecast?hours=" + pasted} {
			send(key, http.MethodGet, "/v1/budgets/"+path, "")
		}
	}
	stored := &strings.Builder{}
	for key, value := range s.store.values {
		stored.WriteString(key + string(value))
	}
	for place, text := range map[string]string{"an answer": answers.String(), "the log": logged.String(), "the store": stored.String()} {
		for _, secret := range []string{pasted, fullEmail} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds %s", place, secret)
			}
		}
	}
	if !strings.Contains(answers.String(), "a…@example.com") || !strings.Contains(stored.String(), "change-7") {
		t.Error("the run made nothing to search")
	}
}
