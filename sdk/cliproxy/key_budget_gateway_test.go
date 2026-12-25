package cliproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	gatewayConfigEnv = "KEY_BUDGET_TEST_GATEWAY_CONFIG"
	nowhere          = "http://127.0.0.1:1"
)

func TestMain(m *testing.M) {
	if path := os.Getenv(gatewayConfigEnv); path != "" {
		os.Exit(runGateway(path))
	}
	os.Exit(m.Run())
}

func runGateway(path string) int {
	cfg, err := config.LoadConfig(path)
	if err != nil {
		fmt.Println("config:", err)
		return 1
	}
	if stored := os.Getenv(slowStoreEnv); stored != "" {
		if err = serveFromASlowStore(stored); err != nil {
			fmt.Println("store:", err)
			return 1
		}
	}
	if stored := os.Getenv(storeThatStopsEnv); stored != "" {
		if err = serveFromAStoreThatStops(stored); err != nil {
			fmt.Println("store:", err)
			return 1
		}
	}
	if resets := os.Getenv(claudeResetsEnv); resets != "" {
		claudeResetsBaseURL = resets
	}
	service, err := NewBuilder().WithConfig(cfg).WithConfigPath(path).Build()
	if err != nil {
		fmt.Println("build:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if err = service.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Println("run:", err)
		return 1
	}
	return 0
}

const (
	claudeStream = `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":100}}

event: message_stop
data: {"type":"message_stop"}

`
	claudeAnswer = `{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":100}}`
	codexStream  = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}],"usage":{"input_tokens":3000,"input_tokens_details":{"cached_tokens":1000},"output_tokens":200,"output_tokens_details":{"reasoning_tokens":50},"total_tokens":3200}}}

`
	compatAnswer = `{"id":"c","object":"chat.completion","created":1,"model":"house-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":50,"total_tokens":550}}`
)

func fakeUpstream(t *testing.T) (url string, attempts *atomic.Int64) {
	t.Helper()
	attempts = &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stream := ojson.GetBytes(body, "stream").Bool()
		send := func(contentType, answer string) {
			w.Header().Set("Content-Type", contentType)
			_, _ = io.WriteString(w, answer)
		}
		switch {
		case r.Method != http.MethodPost || strings.Contains(r.URL.Path, "count_tokens"):
			http.NotFound(w, r)
			return
		case strings.HasSuffix(r.URL.Path, "/messages") && strings.Contains(r.Header.Get("Authorization")+r.Header.Get("X-Api-Key"), "upstream-limited"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
		case strings.HasSuffix(r.URL.Path, "/messages") && strings.Contains(string(body), stalls):
			opening, _, _ := strings.Cut(claudeStream, "event: content_block_stop")
			send("text/event-stream", opening)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/messages") && stream:
			send("text/event-stream", claudeStream)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			send("application/json", claudeAnswer)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			send("text/event-stream", codexStream)
		default:
			send("application/json", compatAnswer)
		}
		attempts.Add(1)
	}))
	t.Cleanup(server.Close)
	return server.URL, attempts
}

type gatewayFiles struct {
	dir, config, names string
	port               int
	env                []string
}

const (
	firstGatewayPort   = 20000
	gatewayPortBlocks  = 20
	portsOfOneBlock    = 500
	noBlockIsFree      = -1
	portBlockLockNames = "cliproxyapi-gateway-tests-ports-%d.lock"
)

var (
	portBlockOfThisProcess *flock.Flock
	gatewayPortsTaken      atomic.Int64
)

var lockAPortBlock = sync.OnceValue(func() int {
	for i := range gatewayPortBlocks {
		block := (os.Getpid() + i) % gatewayPortBlocks
		lock := flock.New(filepath.Join(os.TempDir(), fmt.Sprintf(portBlockLockNames, block)))
		if locked, err := lock.TryLock(); err == nil && locked {
			portBlockOfThisProcess = lock
			return block
		}
	}
	return noBlockIsFree
})

func portNoOtherServerIsGiven(t *testing.T) int {
	t.Helper()
	block := lockAPortBlock()
	if block == noBlockIsFree {
		t.Fatalf("other test processes hold all %d port blocks", gatewayPortBlocks)
	}
	for range portsOfOneBlock {
		port := firstGatewayPort + block*portsOfOneBlock + int(gatewayPortsTaken.Add(1))%portsOfOneBlock
		if listener, err := net.Listen("tcp", fmt.Sprint("127.0.0.1:", port)); err == nil {
			_ = listener.Close()
			return port
		}
	}
	t.Fatal("no port is free for a gateway")
	return 0
}

func gatewayIn(t *testing.T, upstream, block string) gatewayFiles {
	t.Helper()
	port, dir := portNoOtherServerIsGiven(t), t.TempDir()
	files := gatewayFiles{dir: dir, config: filepath.Join(dir, "config.yaml"), names: filepath.Join(dir, "key-names.json"), port: port}
	var names []string
	for key, name := range map[string]string{"client-product": "product", "client-agent": "agent", "client-manager": "manager", "client-long": "long"} {
		sum := sha256.Sum256([]byte(key))
		names = append(names, fmt.Sprintf("%q:%q", hex.EncodeToString(sum[:]), name))
	}
	if err := os.WriteFile(files.names, []byte(`{"version":1,"names":{`+strings.Join(names, ",")+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	files.write(t, upstream, block)
	return files
}

func (f gatewayFiles) write(t *testing.T, upstream, block string) {
	t.Helper()
	content := fmt.Sprintf(`config-version: 8
server:
  host: 127.0.0.1
  port: %d
  kv-store: {path: %s}
access:
  api-keys: [client-product, client-agent, client-manager, client-long]
routing:
  strategy: fill-first
oauth: {auth-dir: %s}
api-keys:
  claude:
    - name: claude-made-up
      base-url: %s
      keys:
        - {api-key: upstream-limited, priority: 2}
        - {api-key: upstream-good, priority: 1}
  codex:
    - name: codex-made-up
      base-url: %s
      keys: [{api-key: upstream-codex}]
  openai-compatibility:
    - name: house
      base-url: %s/v1
      models: [{name: house-model, alias: house-model}]
      keys: [{api-key: upstream-house}]
`, f.port, filepath.Join(f.dir, "kv.db"), filepath.Join(f.dir, "auths"), upstream, upstream, upstream)
	if err := os.WriteFile(f.config, []byte(content+block), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f gatewayFiles) block() string {
	return fmt.Sprintf(`key-budgets:
  enforce: "off"
  names-file: %s
  keys:
    - {name: product, mode: free}
    - {name: agent, mode: free, subagents-as: swarm}
    - {name: swarm, mode: limited}
    - {name: manager, mode: control}
`, f.names)
}

type gateway struct {
	t       *testing.T
	address string
	process *exec.Cmd
	exited  chan struct{}
	log     *lockedBuffer
}

type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func eventually(t *testing.T, what string, done func() bool, details ...func() string) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(20 * time.Second)
	for !done() {
		select {
		case <-ticker.C:
		case <-deadline:
			for _, detail := range details {
				t.Log(detail())
			}
			t.Fatalf("never happened: %s", what)
		}
	}
}

func (f gatewayFiles) start(t *testing.T) *gateway {
	t.Helper()
	return f.startServing(t, "claude-opus-5-5", "house-model", "gpt-6.2-sol")
}

func (f gatewayFiles) startServing(t *testing.T, models ...string) *gateway {
	t.Helper()
	process := exec.Command(os.Args[0], "-test.run=^$")
	process.Env = []string{gatewayConfigEnv + "=" + f.config, "HOME=" + f.dir, "PATH=" + os.Getenv("PATH"), "HTTP_PROXY=" + nowhere, "HTTPS_PROXY=" + nowhere, "NO_PROXY=127.0.0.1"}
	process.Env = append(process.Env, f.env...)
	process.Dir = f.dir
	g := &gateway{t: t, address: fmt.Sprintf("127.0.0.1:%d", f.port), process: process, exited: make(chan struct{}), log: &lockedBuffer{}}
	process.Stdout, process.Stderr = g.log, g.log
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = process.Wait()
		close(g.exited)
	}()
	t.Cleanup(func() { g.end(syscall.SIGKILL) })
	var last string
	eventually(t, "the gateway answers", func() bool {
		select {
		case <-g.exited:
			t.Fatalf("the gateway stopped:\n%s", g.log)
		default:
		}
		code, body := g.call(http.MethodGet, "/v1/models", "client-product", "", nil)
		last = fmt.Sprint(code, " ", body)
		return code == http.StatusOK && !slices.ContainsFunc(models, func(model string) bool { return !strings.Contains(body, model) })
	}, func() string { return last })
	return g
}

func (g *gateway) end(how syscall.Signal) {
	_ = g.process.Process.Signal(how)
	<-g.exited
}

func (g *gateway) call(method, path, key, body string, header map[string]string) (int, string) {
	request, err := http.NewRequest(method, "http://"+g.address+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(answer)
}

func (g *gateway) mustCall(path, key, body string, header map[string]string) string {
	g.t.Helper()
	code, answer := g.call(http.MethodPost, path, key, body, header)
	if code != http.StatusOK || !strings.Contains(answer, "hello") {
		g.t.Errorf("%s: %d %s", path, code, answer)
	}
	return answer
}

func (g *gateway) status(key string) ojson.Result {
	_, body := g.call(http.MethodGet, "/v1/budgets", key, "", nil)
	return ojson.Parse(body)
}

func (g *gateway) used(name string) ojson.Result {
	return g.status("client-manager").Get(`keys.#(key=="` + name + `")`)
}

const stalls = "stop halfway"

const (
	claudeCall       = `{"model":"claude-opus-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	claudeStreamCall = `{"model":"claude-opus-5-5","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	codexCall        = `{"model":"gpt-6.2-sol","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	houseCall        = `{"model":"house-model","messages":[{"role":"user","content":"hi"}]}`
)

func (g *gateway) websocketTurns(key string, turns ...string) {
	g.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/responses", http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, turn := range turns {
		if err = conn.WriteMessage(websocket.TextMessage, []byte(turn)); err != nil {
			g.t.Fatal(err)
		}
		for {
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				g.t.Fatal(errRead)
			}
			kind := ojson.GetBytes(frame, "type").String()
			if kind == "error" || kind == "response.failed" {
				g.t.Fatalf("turn failed: %s", frame)
			}
			if kind == "response.completed" {
				break
			}
		}
	}
}

func TestGatewayCountsEveryKindOfCallAndKeepsItOverARestart(t *testing.T) {
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	g := files.start(t)

	g.mustCall("/v1/messages", "client-product", claudeCall, nil)
	g.mustCall("/v1/messages", "client-product", claudeStreamCall, nil)
	g.mustCall("/v1/responses", "client-product", codexCall, nil)
	g.mustCall("/v1/chat/completions", "client-product", houseCall, nil)
	g.mustCall("/v1/messages", "client-agent", claudeStreamCall, map[string]string{"X-Claude-Code-Agent-Id": "a1"})
	turn := `{"type":"response.create","model":"gpt-6.2-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	continued := `{"type":"response.create","model":"gpt-6.2-sol","previous_response_id":"resp_1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"more"}]}]}`
	spawned := `{"type":"response.create","model":"gpt-6.2-sol","client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	g.websocketTurns("client-agent", turn, continued, spawned)

	succeeded := func(name string) int64 {
		return g.used(name).Get("today.calls").Int()
	}
	eventually(t, "every call is counted", func() bool { return succeeded("product") >= 4 && succeeded("agent") >= 2 && succeeded("swarm") >= 2 })
	for name, want := range map[string]struct{ claude, codex int64 }{"product": {2, 1}, "agent": {0, 2}, "swarm": {1, 1}} {
		tokens := g.used(name).Get("today.tokens")
		house := int64(0)
		if name == "product" {
			house = 1
		}
		if got, expect := tokens.Get("uncached").Int(), want.claude*1000+want.codex*2000+house*500; got != expect {
			t.Errorf("%s: %d uncached, want %d: %s", name, got, expect, g.used(name).Raw)
		}
		if got, expect := tokens.Get("cache_read").Int(), want.claude*2000+want.codex*1000; got != expect {
			t.Errorf("%s: %d cache reads, want %d", name, got, expect)
		}
		if got, expect := tokens.Get("output").Int(), want.claude*100+want.codex*200+house*50; got != expect {
			t.Errorf("%s: %d output, want %d", name, got, expect)
		}
		if usd := g.used(name).Get("week.usd").Float(); usd <= 0 {
			t.Errorf("%s: %v dollars", name, usd)
		}
	}
	if unpriced := g.status("client-manager").Get("unpriced_models").Raw; unpriced != `["house-model"]` {
		t.Errorf("unpriced: %s", unpriced)
	}
	if own := g.status("client-product"); own.Get("keys.#").Int() != 1 || own.Get("keys.0.key").String() != "product" {
		t.Errorf("a key sees %s", own.Get("keys").Raw)
	}
	if code, body := g.call(http.MethodPost, "/v1/messages", "client-manager", claudeCall, nil); code != http.StatusForbidden || !strings.Contains(body, "control_key") {
		t.Errorf("the control key: %d %s", code, body)
	}

	before := g.status("client-manager").Get("keys").Raw
	g.end(syscall.SIGTERM)
	again := files.start(t)
	eventually(t, "the use before the restart is back", func() bool { return again.status("client-manager").Get("keys").Raw == before })

	const burst = 40
	for range burst {
		again.mustCall("/v1/messages", "client-product", claudeCall, nil)
	}
	again.end(syscall.SIGTERM)
	third := files.start(t)
	want := ojson.Parse(before).Get(`#(key=="product").today.tokens.uncached`).Int() + burst*1000
	eventually(t, "calls right before the stop are kept", func() bool { return third.used("product").Get("today.tokens.uncached").Int() == want })

	for _, output := range []string{g.log.String(), again.log.String(), third.log.String(), third.status("client-manager").Raw} {
		for _, secret := range []string{"client-product", "client-agent", "client-manager", "upstream-good", "upstream-codex"} {
			if strings.Contains(output, secret) {
				t.Errorf("%s is in the log or the status", secret)
			}
		}
	}
}

func (g *gateway) leaveMidStream(key string, header map[string]string) {
	g.t.Helper()
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+g.address+"/v1/messages", strings.NewReader(strings.Replace(claudeStreamCall, `"hi"`, `"`+stalls+`"`, 1)))
	if err != nil {
		g.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	for lines := bufio.NewScanner(response.Body); lines.Scan(); {
		if strings.Contains(lines.Text(), "hello") {
			return
		}
	}
	g.t.Fatal("the stream ended before the client left")
}

func TestAClientThatLeavesMidStreamIsChargedForTheTokensSeen(t *testing.T) {
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	files.write(t, upstream, files.block())
	g := files.start(t)
	g.leaveMidStream("client-agent", nil)
	g.leaveMidStream("client-agent", map[string]string{"X-Claude-Code-Agent-Id": "a1"})
	for _, name := range []string{"agent", "swarm"} {
		eventually(t, name+" is charged", func() bool {
			today := g.used(name).Get("today")
			return today.Get("tokens.uncached").Int() == 1000 && today.Get("tokens.cache_read").Int() == 2000 && today.Get("tokens.output").Int() == 1 && today.Get("usd").Float() > 0
		}, func() string { return g.used(name).Raw })
	}
	if used := g.used("product").Get("today.tokens.uncached").Int(); used != 0 {
		t.Errorf("another key is charged %d tokens", used)
	}
}

func TestBudgetTroubleNeverFailsACall(t *testing.T) {
	upstream, attempts := fakeUpstream(t)
	for name, test := range map[string]struct {
		prepare func(t *testing.T, files *gatewayFiles)
		problem string
		counted bool
	}{
		"kv.db is damaged": {
			prepare: func(t *testing.T, files *gatewayFiles) {
				if err := os.WriteFile(filepath.Join(files.dir, "kv.db"), bytes.Repeat([]byte("no database "), 5000), 0o600); err != nil {
					t.Fatal(err)
				}
				files.write(t, upstream, files.block())
			},
			problem: "ledger_not_loaded", counted: true,
		},
		"the names file is missing": {
			prepare: func(t *testing.T, files *gatewayFiles) {
				if err := os.Remove(files.names); err != nil {
					t.Fatal(err)
				}
				files.write(t, upstream, strings.Replace(files.block(), `"off"`, `"on"`, 1)+"    - {name: other, mode: spare}\n")
			},
			problem: "names_file_missing", counted: true,
		},
		"the block is bad": {
			prepare: func(t *testing.T, files *gatewayFiles) {
				files.write(t, upstream, "key-budgets:\n  enforce: sometimes\n  keys: 7\n")
			},
			problem: "bad_block",
		},
		"there is no block": {prepare: func(*testing.T, *gatewayFiles) {}},
	} {
		t.Run(name, func(t *testing.T) {
			files := gatewayIn(t, upstream, "")
			test.prepare(t, &files)
			g := files.start(t)
			before := attempts.Load()
			g.mustCall("/v1/messages", "client-product", claudeCall, nil)
			g.mustCall("/v1/messages", "client-product", claudeStreamCall, nil)
			g.mustCall("/v1/responses", "client-product", codexCall, nil)
			g.mustCall("/v1/messages", "client-agent", claudeCall, nil)
			if attempts.Load()-before < 4 {
				t.Errorf("%d attempts upstream", attempts.Load()-before)
			}
			status := g.status("client-product")
			if status.Get("enabled").Bool() != test.counted {
				t.Errorf("status: %s", status.Raw)
			}
			if test.problem != "" {
				eventually(t, test.problem, func() bool {
					return strings.Contains(g.status("client-product").Get("problems.#.code").Raw, test.problem)
				})
			}
			g.end(syscall.SIGTERM)
			if strings.Contains(g.log.String(), "panic") {
				t.Errorf("log:\n%s", g.log)
			}
		})
	}
}

func TestBlockChangesWhileTheGatewayRuns(t *testing.T) {
	upstream, _ := fakeUpstream(t)
	files := gatewayIn(t, upstream, "")
	g := files.start(t)
	if got := g.status("client-product").Raw; got != `{"version":1,"enabled":false}` {
		t.Fatalf("without a block: %s", got)
	}
	eventually(t, "the file watcher runs", func() bool { return strings.Contains(g.log.String(), "file watcher started") })
	files.write(t, upstream, files.block())
	eventually(t, "the new block is in force", func() bool { return g.status("client-product").Get("enabled").Bool() }, g.log.String)
	g.mustCall("/v1/messages", "client-product", claudeCall, nil)
	eventually(t, "the call is counted", func() bool { return g.used("product").Get("today.tokens.uncached").Int() == 1000 })

	files.write(t, upstream, strings.Replace(files.block(), "mode: free}", "mode: limited}", 1))
	eventually(t, "the bad block is named", func() bool {
		return g.status("client-product").Get("problems.0.code").String() == "bad_block"
	})
	g.mustCall("/v1/messages", "client-product", claudeCall, nil)
	eventually(t, "the last good block still counts", func() bool { return g.used("product").Get("today.tokens.uncached").Int() == 2000 })

	files.write(t, upstream, "")
	eventually(t, "the block is gone", func() bool { return !g.status("client-product").Get("enabled").Bool() })
	g.mustCall("/v1/messages", "client-manager", claudeCall, nil)
}

func TestPartsAreFlushedInOrderBeforeTheLedger(t *testing.T) {
	service := &Service{}
	var order []string
	add := func(name string, flush func() error) {
		service.flushBeforeKeyBudgetLedger(name, func(ctx context.Context) error {
			if _, limited := ctx.Deadline(); !limited {
				t.Errorf("%s has no time limit", name)
			}
			order = append(order, name)
			return flush()
		})
	}
	add("feed", func() error { return errors.New("disk full") })
	add("changes", func() error { panic("boom") })
	add("rates", func() error { return nil })
	service.flushKeyBudgetsBeforeStoreCloses()
	if got := strings.Join(order, " "); got != "feed changes rates" {
		t.Errorf("flushed %s", got)
	}
}

func TestStuckPartLeavesTheLedgerItsTime(t *testing.T) {
	service := &Service{}
	release := make(chan struct{})
	defer close(release)
	service.flushBeforeKeyBudgetLedger("stuck", func(context.Context) error { <-release; return nil })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	flushKeyBudgetParts(ctx, keyBudgetPartsFlushTimeout, service.keyBudgetParts)
	if keyBudgetPartsFlushTimeout+keyBudgetFeedFlushTimeout >= keyBudgetsShutdownTimeout {
		t.Error("the parts may take all of the shutdown's time")
	}
}
