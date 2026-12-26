//go:build realclis

package cliproxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

const (
	longWords      = 300
	asksForAHelper = "please use-a-helper"
	asksTheHelper  = "you are the-helper so say hello"
	mainGoesOn     = "the main thread goes on"
)

var (
	stepID   = regexp.MustCompile(`"(?:tool_use_id|call_id)":"(?:toolu|call)_step_(\d+)"`)
	upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
)

func stepsDone(body string) (n int) {
	if strings.Contains(body, "function_call_output") || strings.Contains(body, "tool_result") {
		for _, m := range stepID.FindAllStringSubmatch(body, -1) {
			if k, _ := strconv.Atoi(m[1]); k > n {
				n = k
			}
		}
	}
	return
}

func scenario(body string) string {
	switch {
	case strings.Contains(body, asksForAHelper):
		return "main"
	case strings.Contains(body, asksTheHelper):
		return "helper"
	case strings.Contains(body, "use-the-tools") || stepsDone(body) > 0:
		return "tools"
	case strings.Contains(body, "long-stream"):
		return "long"
	}
	return "hello"
}

func codexEvents(body string, emit func(string)) {
	usage := `"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":1020}`
	id := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	emit(`{"type":"response.created","response":{"id":"` + id + `","object":"response","status":"in_progress","output":[]}}`)
	finish := func(item string) {
		emit(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)
		emit(`{"type":"response.completed","response":{"id":"` + id + `","object":"response","status":"completed","output":[` + item + `],` + usage + `}}`)
	}
	if ojson.Get(body, "generate").Raw == "false" {
		emit(`{"type":"response.completed","response":{"id":"` + id + `","object":"response","status":"completed","output":[],` + usage + `}}`)
		return
	}
	message := func(text string) string {
		return `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + text + `","annotations":[]}]}`
	}
	switch what := scenario(body); what {
	case "hello":
		finish(message("hello from the fake"))
	case "tools":
		done := stepsDone(body)
		if done >= 3 {
			finish(message("the tools are done"))
			return
		}
		name, args := "", ""
		for _, tool := range ojson.Get(body, "tools").Array() {
			n := tool.Get("name").String()
			switch n {
			case "exec_command":
				name, args = n, fmt.Sprintf(`{\"cmd\":\"echo step-%d\"}`, done+1)
			case "shell_command":
				name, args = n, fmt.Sprintf(`{\"command\":\"echo step-%d\"}`, done+1)
			case "shell":
				name, args = n, fmt.Sprintf(`{\"command\":[\"bash\",\"-lc\",\"echo step-%d\"]}`, done+1)
			}
		}
		if name == "" {
			name, args = "exec_command", fmt.Sprintf(`{\"cmd\":\"echo step-%d\"}`, done+1)
		}
		finish(fmt.Sprintf(`{"id":"fc_%d","type":"function_call","status":"completed","call_id":"call_step_%d","name":"%s","arguments":"%s"}`, done+1, done+1, name, args))
	case "long":
		emit(`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"in_progress","content":[]}}`)
		emit(`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`)
		var all strings.Builder
		for i := 1; i <= longWords; i++ {
			word := fmt.Sprintf("word-%d ", i)
			all.WriteString(word)
			emit(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"` + word + `"}`)
			time.Sleep(50 * time.Millisecond)
		}
		finish(message(all.String()))
	}
}

func claudeEvents(body string, emit func(string)) {
	emit(`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":1}}}`)
	stop := "end_turn"
	text := func(words ...string) {
		emit(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		for _, word := range words {
			emit(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + word + `"}}`)
			if len(words) > 1 {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	callTool := func(id, name, args string) {
		stop = "tool_use"
		emit(fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, id, name))
		emit(fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%s}}`, strconv.Quote(args)))
	}
	switch scenario(body) {
	case "hello":
		text("hello from the fake")
	case "helper":
		text("hello from the helper")
	case "main":
		if strings.Contains(body, `"tool_use_id":"toolu_helper"`) {
			text(mainGoesOn)
			break
		}
		for _, tool := range ojson.Get(body, "tools").Array() {
			if name := tool.Get("name").String(); name == "Agent" || name == "Task" {
				callTool("toolu_helper", name, `{"description":"a helper","subagent_type":"general-purpose","run_in_background":false,"prompt":"`+asksTheHelper+`"}`)
				break
			}
		}
	case "tools":
		done := stepsDone(body)
		if done >= 3 {
			text("the tools are done")
			break
		}
		name, args := "Bash", fmt.Sprintf(`{"command":"echo step-%d","description":"a step"}`, done+1)
		for _, tool := range ojson.Get(body, "tools").Array() {
			if n := tool.Get("name").String(); n == "functions__exec" {
				script := fmt.Sprintf(`text((await tools.exec_command({cmd: "echo step-%d"})).output)`, done+1)
				name, args = n, `{"input":`+strconv.Quote(script)+`}`
			}
		}
		callTool(fmt.Sprintf("toolu_step_%d", done+1), name, args)
	case "long":
		var words []string
		for i := 1; i <= longWords; i++ {
			words = append(words, fmt.Sprintf("word-%d ", i))
		}
		text(words...)
	}
	emit(`{"type":"content_block_stop","index":0}`)
	emit(`{"type":"message_delta","delta":{"stop_reason":"` + stop + `","stop_sequence":null},"usage":{"output_tokens":20}}`)
	emit(`{"type":"message_stop"}`)
}

func (f *fakeProviders) answerAClient(w http.ResponseWriter, r *http.Request) {
	claude := r.URL.Path == "/v1/messages"
	codex := r.URL.Path == "/backend-api/codex/responses"
	if !claude && !codex {
		f.answer(w, r)
		return
	}
	if codex && websocket.IsWebSocketUpgrade(r) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			codexEvents(string(body), func(event string) { _ = conn.WriteMessage(websocket.TextMessage, []byte(event)) })
		}
	}
	raw, _ := io.ReadAll(r.Body)
	body := string(raw)
	if claude && f.refuses(w, f.claudeSays.Load(), true) || codex && f.refuses(w, f.codexSays.Load(), false) {
		return
	}
	if claude && !ojson.Get(body, "stream").Bool() {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, claudeAnswer)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(event string) {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ojson.Get(event, "type").String(), event)
		_ = http.NewResponseController(w).Flush()
	}
	if claude {
		if scenario(body) == "main" {
			f.mainAsked.Store(body)
		}
		claudeEvents(body, emit)
	} else {
		codexEvents(body, emit)
	}
}

var aCallCosts24Dollars = map[string]any{
	"claude-opus-5-5": map[string]int{"input": 24000, "output": 0, "cache-read": 0, "cache-write-5m": 0, "cache-write-1h": 0},
	"gpt-6.2-sol":     map[string]int{"input": 24000, "output": 0, "cache-read": 0},
}

type clientKey struct {
	Name        string `yaml:"name"`
	Mode        string `yaml:"mode"`
	SubagentsAs string `yaml:"subagents-as"`
}

type realClis struct {
	*gateway
	fake  *fakeProviders
	files gatewayFiles
	block string
	keys  []clientKey

	codexModel string
}

func (r *realClis) names() (names []string) {
	for _, key := range r.keys {
		names = append(names, key.Name)
	}
	return names
}

func (r *realClis) firstWith(is func(clientKey) bool) clientKey {
	r.t.Helper()
	at := slices.IndexFunc(r.keys, is)
	if at < 0 {
		r.t.Fatal("the block has no key for this part of the check")
	}
	return r.keys[at]
}

func (r *realClis) firstOf(mode string) clientKey {
	r.t.Helper()
	return r.firstWith(func(key clientKey) bool { return key.Mode == mode })
}

func (r *realClis) readBlock(t *testing.T, enforce string, prices map[string]any) {
	content, err := os.ReadFile(os.Getenv("KEY_BUDGETS_BLOCK"))
	if err != nil {
		t.Fatal(err)
	}
	block := map[string]any{}
	keys := struct{ Keys []clientKey }{}
	if err = yaml.Unmarshal(content, &block); err != nil {
		t.Fatal(err)
	}
	if err = yaml.Unmarshal(content, &keys); err != nil {
		t.Fatal(err)
	}
	block["enforce"], block["names-file"] = enforce, r.files.names
	for _, key := range block["keys"].([]any) {
		if named := key.(map[string]any); named["mode"] == "free" {
			named["may-have-children"] = true
		}
	}
	if prices != nil {
		block["prices"] = prices
	}
	if content, err = yaml.Marshal(map[string]any{"key-budgets": block}); err != nil {
		t.Fatal(err)
	}
	r.block, r.keys = string(content), keys.Keys
}

func startForRealClis(t *testing.T, enforce, routes string, prices map[string]any, codexSays int32, codexWebsockets bool) *realClis {
	t.Helper()
	fake := fakeProvidersBehindAProxy(t)
	fake.instead = fake.answerAClient
	fake.noFreeReset.Store(true)
	fake.claudeUsed.Store(20)
	fake.codexUsed.Store(20)
	fake.codexSays.Store(codexSays)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	r := &realClis{fake: fake, files: gatewayFiles{dir: dir, config: filepath.Join(dir, "config.yaml"), names: filepath.Join(dir, "key-names.json"), port: listener.Addr().(*net.TCPAddr).Port}}
	_ = listener.Close()
	r.readBlock(t, enforce, prices)
	var hashes []string
	for _, name := range r.names() {
		sum := sha256.Sum256([]byte("client-" + name))
		hashes = append(hashes, fmt.Sprintf("%q:%q", hex.EncodeToString(sum[:]), name))
	}
	mustWrite(t, r.files.names, `{"version":1,"names":{`+strings.Join(hashes, ",")+`}}`)
	r.files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	r.files.addLogin(t, "codex", "bert@example.com", fake.proxyURL, false)
	if codexWebsockets {
		file := filepath.Join(dir, "auths", "codex-bert@example.com.json")
		content, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		mustWrite(t, file, strings.Replace(string(content), "{", `{"websockets":true,`, 1))
	}
	r.write(t, "history-1", routes)
	process := exec.Command(os.Getenv("GATEWAY_BINARY"), "-config", r.files.config)
	process.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "HTTP_PROXY=" + nowhere, "HTTPS_PROXY=" + nowhere, "NO_PROXY=127.0.0.1", "SSL_CERT_FILE=" + fake.certFile}
	process.Dir = dir
	g := &gateway{t: t, address: fmt.Sprintf("127.0.0.1:%d", r.files.port), process: process, exited: make(chan struct{}), log: &lockedBuffer{}}
	process.Stdout, process.Stderr = g.log, g.log
	if err = process.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = process.Wait(); close(g.exited) }()
	t.Cleanup(func() {
		g.end(syscall.SIGKILL)
		if strings.Contains(g.log.String(), "panic") {
			t.Errorf("the gateway panicked: %s", g.log)
		}
	})
	r.gateway = g
	eventually(t, "the gateway lists the models", func() bool {
		_, body := g.call(http.MethodGet, "/v1/models", "client-"+r.keys[0].Name, "", nil)
		return strings.Contains(body, "gpt-6.2-sol") && strings.Contains(body, "claude-opus-5-5")
	}, g.log.String)
	return r
}

func (r *realClis) write(t *testing.T, history, routes string) {
	content := fmt.Sprintf(`config-version: 8
server: {host: 127.0.0.1, port: %d, kv-store: {path: %s}}
access: {api-keys: [%s]}
%srouting:
  strategy: weighted-round-robin
  session-affinity: true
  session-affinity-ttl: 20m
  session-affinity-subagents: true
  session-affinity-rebind-on: any
  retry: {request-retry: 3, max-retry-credentials: 0, max-retry-interval: 30}
oauth: {auth-dir: %s}
observability:
  usage: {usage-statistics-enabled: true, history: {enabled: true, dir: %s}}
%s`, r.files.port, filepath.Join(r.files.dir, "kv.db"), "client-"+strings.Join(r.names(), ", client-"), routes, filepath.Join(r.files.dir, "auths"), filepath.Join(r.files.dir, history), r.block)
	mustWrite(t, r.files.config, content)
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *realClis) budgets() ojson.Result { return r.status("client-" + r.firstOf("control").Name) }

func (r *realClis) of(provider string) ojson.Result {
	return r.budgets().Get(`providers.#(provider=="` + provider + `")`)
}

func (r *realClis) usd(key string) float64 {
	return r.budgets().Get(`keys.#(key=="` + key + `").today.usd`).Float()
}

func (r *realClis) charge(key, provider string) {
	r.t.Helper()
	if code, answer := r.tryToCharge(key, provider); code != http.StatusOK {
		r.t.Fatalf("%s on %s: %d %s", key, provider, code, answer)
	}
}

func (r *realClis) tryToCharge(key, provider string) (code int, answer string) {
	r.t.Helper()
	path, body := "/v1/messages", claudeCall
	if provider == "codex" {
		path, body = "/v1/responses", codexCall
	}
	before := r.usd(key)
	if code, answer = r.call(http.MethodPost, path, "client-"+key, body, nil); code != http.StatusOK {
		return code, answer
	}
	eventually(r.t, "charged", func() bool { return r.usd(key) >= before+23 }, func() string { return r.budgets().Raw })
	return code, answer
}

func usedItsPace(key string, code int, answer string) bool {
	refusal := ojson.Get(answer, "error")
	return code == http.StatusTooManyRequests && refusal.Get("code").String() == "gateway_key_budget" &&
		refusal.Get("key").String() == key && refusal.Get("reason").String() == coreauth.BudgetReasonPace
}

func (r *realClis) waitForPots() {
	r.t.Helper()
	show := func() string { return r.budgets().Get("providers").Raw + r.log.String() }
	eventually(r.t, "the watcher runs", func() bool { return strings.Contains(r.log.String(), "file watcher started") }, show)
	eventually(r.t, "the levels are read", func() bool {
		return r.of("codex").Get("logins.0.used_percent").Raw == "20" && r.of("claude").Get("logins.0.used_percent").Raw == "20"
	}, show)
	for range 5 {
		r.charge(r.firstOf("free").Name, "codex")
	}
	r.fake.codexUsed.Add(10)
	r.write(r.t, "history-2", "")
	eventually(r.t, "the Codex rate is learned", func() bool { return r.of("codex").Get("logins.0.usd_per_percent").Type == ojson.Number }, show)
	for _, provider := range []string{"claude", "codex"} {
		eventually(r.t, provider+" has a pot", func() bool { return r.of(provider).Get("pot.usd").Float() > 0 }, show)
	}
}

func (r *realClis) emptyThePot(provider string) {
	r.t.Helper()
	for calls := 0; r.of(provider).Get("pot.usd").Float() > 0; calls++ {
		if calls > 40 {
			r.t.Fatal(r.of(provider).Raw)
		}
		key := r.firstOf("limited").Name
		code, answer := r.tryToCharge(key, provider)
		if usedItsPace(key, code, answer) {
			return
		}
		if code != http.StatusOK {
			r.t.Fatalf("%s on %s: %d %s", key, provider, code, answer)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

type front struct {
	url  string
	mu   sync.Mutex
	seen []string
}

func (f *front) add(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, fmt.Sprintf(format, args...))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(s int)           { r.status = s; r.ResponseWriter.WriteHeader(s) }
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *realClis) front(t *testing.T) *front {
	f := &front{}
	target, _ := url.Parse("http://" + r.address)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if !websocket.IsWebSocketUpgrade(q) {
			rec := &statusRecorder{w, 200}
			proxy.ServeHTTP(rec, q)
			f.add("%s %s %d", q.Method, q.URL.Path, rec.status)
			return
		}
		header := http.Header{}
		for name, values := range q.Header {
			if !strings.HasPrefix(name, "Sec-Websocket") && name != "Connection" && name != "Upgrade" {
				header[name] = values
			}
		}
		up, response, err := websocket.DefaultDialer.Dial("ws://"+r.address+q.URL.RequestURI(), header)
		if err != nil {
			status := 502
			if response != nil {
				status = response.StatusCode
			}
			f.add("WS upgrade refused %d", status)
			w.WriteHeader(status)
			return
		}
		defer func() { _ = up.Close() }()
		down, err := upgrader.Upgrade(w, q, nil)
		if err != nil {
			return
		}
		defer func() { _ = down.Close() }()
		f.add("WS open")
		go func() {
			defer func() { _ = up.Close() }()
			for {
				kind, frame, errRead := down.ReadMessage()
				if errRead != nil {
					return
				}
				name := ojson.GetBytes(frame, "type").String()
				if ojson.GetBytes(frame, "generate").Raw == "false" {
					name += " (prewarm)"
				}
				f.add("WS > %s", name)
				if up.WriteMessage(kind, frame) != nil {
					return
				}
			}
		}()
		for {
			kind, frame, errRead := up.ReadMessage()
			if errRead != nil {
				if !websocket.IsCloseError(errRead, 1000) && !strings.Contains(errRead.Error(), "use of closed") {
					f.add("WS closed by the gateway: %v", errRead)
				}
				return
			}
			if name := ojson.GetBytes(frame, "type").String(); name == "error" || name == "response.failed" {
				f.add("WS < %s %s", name, ojson.GetBytes(frame, "status").Raw)
			}
			if down.WriteMessage(kind, frame) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

var (
	atOnce  = make(chan struct{}, 5)
	prompts = map[string]string{"hello": "say hello", "tools": "use-the-tools please", "long": "give me a long-stream", "helper": asksForAHelper}
	answers = map[string][]string{"hello": {"hello from the fake"}, "tools": {"the tools are done"}, "long": {"word-1 ", fmt.Sprint("word-", longWords)}, "helper": {mainGoesOn}}
	clis    = []string{"claude", "codex-http", "codex-ws"}
	whats   = []string{"hello", "tools", "long"}
)

func (r *realClis) run(t *testing.T, cli, key, what string) (said string, requests []string, served bool) {
	t.Helper()
	return r.runWith(t, cli, "client-"+key, what)
}

func (r *realClis) runWith(t *testing.T, cli, key, what string) (said string, requests []string, served bool) {
	t.Helper()
	atOnce <- struct{}{}
	defer func() { <-atOnce }()
	f, home := r.front(t), t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LANG=C.UTF-8", "TERM=dumb"}
	args := []string{"claude", "-p", prompts[what], "--model", "claude-opus-5-5", "--allowedTools", "Bash,Agent,Task"}
	if cli == "claude" {
		env = append(env, "CLAUDE_CONFIG_DIR="+home, "ANTHROPIC_BASE_URL="+f.url, "ANTHROPIC_AUTH_TOKEN="+key, "DISABLE_TELEMETRY=1", "DISABLE_AUTOUPDATER=1", "DISABLE_ERROR_REPORTING=1")
	} else {
		env = append(env, "CODEX_HOME="+home)
		mustWrite(t, filepath.Join(home, "config.toml"), fmt.Sprintf("model = %q\nmodel_provider = \"gw\"\n[model_providers.gw]\nname = \"gw\"\nbase_url = \"%s/v1\"\nwire_api = \"responses\"\nrequires_openai_auth = true\nsupports_websockets = %t\n[analytics]\nenabled = false\n", cmp.Or(r.codexModel, "gpt-6.2-sol"), f.url, cli == "codex-ws"))
		mustWrite(t, filepath.Join(home, "auth.json"), `{"OPENAI_API_KEY":"`+key+`"}`)
		args = []string{"codex", "exec", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", prompts[what]}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env, cmd.Dir = env, home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	said, served = out.String(), err == nil
	for _, part := range answers[what] {
		served = served && strings.Contains(said, part)
	}
	if what == "tools" && cli != "claude" {
		served = served && strings.Contains(said, "step-3")
	}
	said = regexp.MustCompile(`word-1 .*word-300`).ReplaceAllString(said, "word-1 … word-300")
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Logf("served %t, exit %v, requests: %s", served, err, strings.Join(f.seen, " | "))
	return said, f.seen, served
}

func (r *realClis) expectServed(t *testing.T, label, cli, key, what string, want bool) {
	t.Run(strings.Join([]string{label, key, cli, what}, "/"), func(t *testing.T) {
		t.Parallel()
		said, _, served := r.run(t, cli, key, what)
		if served != want {
			t.Errorf("served %t, want %t:\n%s", served, want, said)
		} else if !served {
			t.Logf("the client says:\n%s", said)
		}
	})
}

func TestRealClisWhileNothingIsEnforced(t *testing.T) {
	t.Parallel()
	overHTTP := startForRealClis(t, "off", "", nil, aLoginServes, false)
	overWebsockets := startForRealClis(t, "off", "", nil, aLoginServes, true)
	for _, cli := range clis {
		for _, key := range overHTTP.keys {
			for _, what := range whats {
				if what == "hello" || key == overHTTP.firstOf(key.Mode) && key.Mode != "control" {
					overHTTP.expectServed(t, "off", cli, key.Name, what, key.Mode == "free" || key.Mode == "limited")
				}
			}
		}
	}
	for _, mode := range []string{"free", "limited"} {
		for _, what := range whats {
			overWebsockets.expectServed(t, "off, provider websockets", "codex-ws", overWebsockets.firstOf(mode).Name, what, true)
		}
	}
}

func TestRealClisWithAnEmptyPot(t *testing.T) {
	t.Parallel()
	r := startForRealClis(t, "on", "", aCallCosts24Dollars, aLoginServes, false)
	r.waitForPots()
	r.emptyThePot("claude")
	r.emptyThePot("codex")
	for _, cli := range clis {
		for _, key := range r.keys {
			for _, what := range whats {
				if what == "hello" || key == r.firstOf(key.Mode) && key.Mode != "control" {
					r.expectServed(t, "on", cli, key.Name, what, key.Mode == "free")
				}
			}
		}
	}
}

func TestRealClisWithAUsedUpCodexLogin(t *testing.T) {
	t.Parallel()
	alone := startForRealClis(t, "on", "", nil, aLoginIsUsedUp, false)
	routed := startForRealClis(t, "on", "model-routing: {enabled: true, routes: [{model: gpt-6.2-sol, fallbacks: [{model: claude-opus-5-5}]}]}\n", nil, aLoginIsUsedUp, false)
	for _, mode := range []string{"free", "limited"} {
		for _, cli := range clis {
			alone.expectServed(t, "used up", cli, alone.firstOf(mode).Name, "hello", cli == "claude")
			if cli == "claude" {
				continue
			}
			for _, what := range whats {
				routed.expectServed(t, "used up, with a route", cli, routed.firstOf(mode).Name, what, true)
			}
		}
	}
}

func TestRealClaudeCodeWhoseHelperIsOnAnotherKey(t *testing.T) {
	t.Parallel()
	for _, pot := range []string{"open", "empty"} {
		t.Run(pot, func(t *testing.T) {
			t.Parallel()
			r := startForRealClis(t, "on", "", aCallCosts24Dollars, aLoginServes, false)
			r.waitForPots()
			main := r.firstWith(func(key clientKey) bool { return key.SubagentsAs != "" })
			if pot == "empty" {
				r.emptyThePot("claude")
			}
			mainBefore, helperBefore := r.usd(main.Name), r.usd(main.SubagentsAs)
			said, requests, served := r.run(t, "claude", main.Name, "helper")
			if !served {
				t.Errorf("the main thread stopped:\n%s", said)
			}
			helperServed := pot == "open"
			eventually(t, "the main thread's use is booked on its key", func() bool { return r.usd(main.Name) >= mainBefore+2*23 }, func() string { return r.budgets().Get("keys").Raw })
			if helperServed {
				eventually(t, "the helper's use is booked on its key", func() bool { return r.usd(main.SubagentsAs) >= helperBefore+23 }, func() string { return r.budgets().Get("keys").Raw })
			} else if now := r.usd(main.SubagentsAs); now != helperBefore {
				t.Errorf("a refused helper is booked: %v, then %v", helperBefore, now)
			}
			if refused := slices.ContainsFunc(requests, func(request string) bool { return strings.HasSuffix(request, " 429") }); refused == helperServed {
				t.Errorf("pot %s: %v", pot, requests)
			}
			body, _ := r.fake.mainAsked.Load().(string)
			result := "nothing"
			for _, message := range ojson.Get(body, "messages").Array() {
				for _, part := range message.Get("content").Array() {
					if part.Get("tool_use_id").String() == "toolu_helper" {
						result = part.Get("content").Raw
					}
				}
			}
			t.Logf("the main thread gets from its helper: %s", result)
			t.Logf("booked: %s +%.0f, %s +%.0f", main.Name, r.usd(main.Name)-mainBefore, main.SubagentsAs, r.usd(main.SubagentsAs)-helperBefore)
			t.Logf("the client says:\n%s", said)
		})
	}
}

func TestRealClisStopAtASpentChildKey(t *testing.T) {
	t.Parallel()
	for _, codexWebsockets := range []bool{false, true} {
		r := startForRealClis(t, "off", "", aCallCosts24Dollars, aLoginServes, codexWebsockets)
		parent := r.firstOf("free").Name
		for _, cli := range clis {
			t.Run(fmt.Sprintf("provider websockets %t/%s", codexWebsockets, cli), func(t *testing.T) {
				t.Parallel()
				id, prewarmsUpstream := cli+"-1", 0
				if codexWebsockets && cli == "codex-ws" {
					prewarmsUpstream = 1
				}
				callsOfOneRun := 1 + prewarmsUpstream
				key := childKeyOf(id)
				if status, answer := r.putChildAs("client-"+parent, id, key, childTerms{cap: fmt.Sprint(24 * callsOfOneRun)}); status != http.StatusOK {
					t.Fatalf("%d %s", status, answer.Raw)
				}
				child := func() ojson.Result {
					_, listed := r.call(http.MethodGet, "/v1/budgets/keys", "client-"+parent, "", nil)
					return ojson.Get(listed, `keys.#(id=="`+id+`")`)
				}
				if said, _, served := r.runWith(t, cli, key, "hello"); !served {
					t.Fatalf("a child with room isn't served:\n%s", said)
				}
				before := child()
				said, requests, served := r.runWith(t, cli, key, "hello")
				t.Logf("the client says:\n%s", said)
				asked := slices.DeleteFunc(slices.Clone(requests), func(request string) bool {
					return !strings.HasPrefix(request, "POST ") && request != "WS > response.create"
				})
				if refused := child().Get("refused").Int() - before.Get("refused").Int(); served || len(asked) != 1 || refused != int64(callsOfOneRun) {
					t.Errorf("served %t, %d refusals, requests: %s", served, refused, strings.Join(requests, " | "))
				}
				if !strings.Contains(said, fmt.Sprintf("Thread budget: this thread is stopped after $%d.00. ", 24*callsOfOneRun)) {
					t.Error("the client doesn't show why")
				}
				if noticed := r.budgets().Get(`keys.#(key=="` + parent + `").last_refused`).Raw; noticed != "[]" {
					t.Errorf("the parent's last_refused: %s", noticed)
				}
			})
		}
	}
}

func TestRealCodexStopsWhenGoogleIsUsedUp(t *testing.T) {
	t.Parallel()
	for _, cli := range []string{"codex-http", "codex-ws"} {
		t.Run(cli, func(t *testing.T) {
			t.Parallel()
			g := startGoogleGateway(t, noRoutes, googleIsUsedUpUntil)
			codex := &realClis{gateway: g.gateway, codexModel: googleModel}
			for _, run := range []string{"the call that uses it up", "the next one"} {
				said, requests, _ := codex.runWith(t, cli, "client-agent", "hello")
				t.Logf("%s: the client says:\n%s", run, said)
				asked := slices.DeleteFunc(slices.Clone(requests), func(request string) bool {
					return !strings.HasPrefix(request, "POST ") && request != "WS > response.create"
				})
				if len(asked) != 1 || !strings.Contains(said, g.fake.opensAt.Local().Format("3:04 PM")) {
					t.Errorf("%s: requests: %s", run, strings.Join(requests, " | "))
				}
			}
			if calls := g.calls.Load(); calls != 1 {
				t.Errorf("%d calls reached Google", calls)
			}
		})
	}
}
