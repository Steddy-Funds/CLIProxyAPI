package cliproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
)

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func secretOfChild(name string) string { return sha256Hex(name)[:32] }

func childKeyOf(name string) string { return keybudget.ChildKeyPrefix + secretOfChild(name) }

func (f gatewayFiles) blockWithChildren() string {
	return strings.Replace(f.block(), "{name: agent, mode: free, ", "{name: agent, mode: free, may-have-children: true, ", 1) +
		"    - {name: long, mode: free, may-have-children: true}\n"
}

func gatewayWithChildren(t *testing.T) (g *gateway, files gatewayFiles, upstream string, attempts func() int64) {
	t.Helper()
	upstream, tried := fakeUpstream(t)
	files = gatewayIn(t, upstream, "")
	files.write(t, upstream, files.blockWithChildren()+"observability: {logs: {debug: true, request-log: true}}\n")
	return files.start(t), files, upstream, tried.Load
}

type childTerms struct {
	cap     string
	expires time.Duration
	ended   bool
	label   string
}

func (g *gateway) putChildAs(caller, id, key string, terms childTerms) (int, ojson.Result) {
	g.t.Helper()
	if terms.cap == "" {
		terms.cap = "null"
	}
	if terms.expires == 0 {
		terms.expires = time.Hour
	}
	body := fmt.Sprintf(`{"key_sha256":%q,"label":%q,"cap_usd":%s,"expires_at":%q,"ended":%t}`,
		sha256Hex(key), terms.label, terms.cap, time.Now().Add(terms.expires).UTC().Format(time.RFC3339), terms.ended)
	status, answer := g.call(http.MethodPut, "/v1/budgets/keys/"+id, caller, body, nil)
	return status, ojson.Parse(answer)
}

func (g *gateway) putChild(id string, terms childTerms) ojson.Result {
	g.t.Helper()
	status, answer := g.putChildAs("client-agent", id, childKeyOf(id), terms)
	if status != http.StatusOK || answer.Get("id").String() != id {
		g.t.Fatalf("put %s: %d %s", id, status, answer.Raw)
	}
	return answer
}

func (g *gateway) children(cursor string) ojson.Result {
	g.t.Helper()
	status, answer := g.call(http.MethodGet, "/v1/budgets/keys?after="+url.QueryEscape(cursor), "client-agent", "", nil)
	if status != http.StatusOK {
		g.t.Fatalf("children: %d %s", status, answer)
	}
	return ojson.Parse(answer)
}

func (g *gateway) child(id string) ojson.Result {
	return g.children("").Get(`keys.#(id=="` + id + `")`)
}

func (g *gateway) neverShows(files gatewayFiles, secrets ...string) {
	g.t.Helper()
	var read []string
	look := func(where, content string) {
		for _, secret := range secrets {
			if strings.Contains(content, secret) {
				g.t.Errorf("a key is in %s", where)
			}
		}
	}
	look("the log", g.log.String())
	err := filepath.WalkDir(files.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(path)
		read = append(read, path)
		look(path, string(content))
		return err
	})
	requestLogs := slices.DeleteFunc(slices.Clone(read), func(path string) bool { return !strings.Contains(path, "messages") })
	if err != nil || len(requestLogs) == 0 || !slices.Contains(read, filepath.Join(files.dir, "kv.db")) {
		g.t.Errorf("read %v: %v", read, err)
	}
}

func usageWithoutTimes(used ojson.Result) string {
	return used.Get("today").Raw + used.Get("week").Raw
}

func TestAChildsCallsCountOnItsParentAsTodayAndOnTheChild(t *testing.T) {
	g, files, upstream, _ := gatewayWithChildren(t)
	plainFiles := gatewayIn(t, upstream, "")
	plainFiles.write(t, upstream, plainFiles.block())
	plain := plainFiles.start(t)
	g.putChild("thread-a", childTerms{cap: "1000", label: "a made-up thread"})
	g.putChild("thread-b", childTerms{})

	turn := `{"type":"response.create","model":"gpt-6.2-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	spawned := `{"type":"response.create","model":"gpt-6.2-sol","client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	work := func(g *gateway, key string) {
		g.mustCall("/v1/messages", key, claudeCall, nil)
		g.mustCall("/v1/messages", key, claudeStreamCall, map[string]string{"X-Claude-Code-Agent-Id": "a1"})
		g.mustCall("/v1/responses", key, codexCall, nil)
		g.mustCall("/v1/chat/completions", key, houseCall, nil)
		g.websocketTurns(key, turn, turn, spawned)
	}
	work(g, childKeyOf("thread-a"))
	work(plain, "client-agent")
	g.mustCall("/v1/messages", childKeyOf("thread-b"), claudeCall, nil)
	plain.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	g.mustCall("/v1/messages", "client-agent", claudeCall, nil)
	plain.mustCall("/v1/messages", "client-agent", claudeCall, nil)

	succeeded := func(g *gateway, name string) int64 { return g.used(name).Get("today.tokens.output").Int() }
	eventually(t, "every call is counted", func() bool {
		return succeeded(plain, "agent") == 3*100+3*200+50 && succeeded(plain, "swarm") == 300 &&
			succeeded(g, "agent") == succeeded(plain, "agent") && succeeded(g, "swarm") == succeeded(plain, "swarm")
	}, func() string {
		return g.used("agent").Raw + "\n" + g.used("swarm").Raw + "\n" + plain.used("agent").Raw + "\n" + plain.used("swarm").Raw
	})
	for _, name := range []string{"agent", "swarm", "product"} {
		if with, without := usageWithoutTimes(g.used(name)), usageWithoutTimes(plain.used(name)); with != without {
			t.Errorf("%s with children\n%s\nand without\n%s", name, with, without)
		}
	}

	tokens := func(id string) string { return g.child(id).Get("tokens").Raw }
	eventually(t, "the child has its calls", func() bool {
		return tokens("thread-a") == `{"input":10500,"cached_input":8000,"cache_write_5m":0,"cache_write_1h":0,"output":1050}`
	}, func() string { return g.children("").Raw })
	if got := tokens("thread-b"); got != `{"input":1000,"cached_input":2000,"cache_write_5m":0,"cache_write_1h":0,"output":100}` {
		t.Errorf("the other child: %s", got)
	}
	if got := g.child("thread-a").Get("unpriced_models").Raw; got != `["house-model"]` {
		t.Errorf("unpriced: %s", got)
	}
	all := g.children("")
	parentAlone := all.Get(`keys.#(id=="thread-b").used_usd`).Float()
	sum := g.used("agent").Get("today.usd").Float() + g.used("swarm").Get("today.usd").Float()
	if got := all.Get("keys.0.used_usd").Float() + 2*parentAlone; got < sum-1e-9 || got > sum+1e-9 {
		t.Errorf("the children and the parent's own call cost %v, the parent's keys %v", got, sum)
	}
	if got := all.Get("parent.used_usd_today").Float(); got != g.used("agent").Get("today.usd").Float() {
		t.Errorf("the parent's day is %v", got)
	}
	if status, answer := g.call(http.MethodGet, "/v1/budgets", childKeyOf("thread-a"), "", nil); status != http.StatusForbidden || ojson.Get(answer, "error.code").String() != "child_key_not_allowed" {
		t.Errorf("the status for a child: %d %s", status, answer)
	}

	next := all.Get("next").String()
	if quiet := g.children(next); quiet.Get("keys").Raw != "[]" || quiet.Get("next").String() == "" {
		t.Errorf("nothing changed: %s", quiet.Raw)
	}
	g.mustCall("/v1/messages", childKeyOf("thread-b"), claudeCall, nil)
	eventually(t, "only the used one is told", func() bool {
		changed := g.children(next).Get("keys")
		return changed.Get("#").Int() == 1 && changed.Get("0.id").String() == "thread-b" && changed.Get("0.tokens.input").Int() == 2000
	})

	before := g.children("").Get("keys").Raw
	g.end(syscall.SIGTERM)
	g.neverShows(files, secretOfChild("thread-a"), secretOfChild("thread-b"))
	again := files.start(t)
	if after := again.children(next); after.Get("keys").Raw != before {
		t.Errorf("after a restart an older cursor gives\n%s\nwant\n%s", after.Get("keys").Raw, before)
	}
	again.mustCall("/v1/messages", childKeyOf("thread-a"), claudeCall, nil)
	if used := again.putChild("thread-a", childTerms{ended: true}).Get("used_usd").Float(); used < ojson.Parse(before).Get("0.used_usd").Float() {
		t.Errorf("a put after the restart answers %v", used)
	}
	again.end(syscall.SIGTERM)

	if err := os.Rename(filepath.Join(files.dir, "kv.db"), filepath.Join(files.dir, "lost.db")); err != nil {
		t.Fatal(err)
	}
	lost := files.start(t)
	lost.refusesChild("after a lost store", childKeyOf("thread-b"), nil, http.StatusUnauthorized, "child_key_unknown")
	if used := lost.putChild("thread-b", childTerms{}).Get("used_usd").Raw; used != "0" {
		t.Errorf("a new count begins at %s", used)
	}
	if since := lost.child("thread-b").Get("counting_since").String(); since <= ojson.Parse(before).Get("1.counting_since").String() {
		t.Errorf("counting since %s", since)
	}
	lost.mustCall("/v1/messages", childKeyOf("thread-b"), claudeCall, nil)
}

func (g *gateway) refusesChild(what, key string, header map[string]string, status int, code string) {
	g.t.Helper()
	got, body := g.call(http.MethodPost, "/v1/messages", key, claudeCall, header)
	refusal := ojson.Parse(body).Get("error")
	if got != status || refusal.Get("code").String() != code || refusal.Get("message").String() == "" || refusal.Get("type").String() == "" {
		g.t.Errorf("%s: %d %s, want %d %s", what, got, body, status, code)
	}
}

func TestAChildKeyBesideItsParentsDecidesOnARealGateway(t *testing.T) {
	g, files, _, attempts := gatewayWithChildren(t)
	g.putChild("known", childTerms{})
	g.putChild("ended", childTerms{ended: true})
	g.putChild("expired", childTerms{expires: -time.Minute})
	tried := attempts()
	refusals := map[string]string{"ended": "child_key_ended", "expired": "child_key_ended", "nobody": "child_key_unknown"}
	for _, name := range slices.Sorted(maps.Keys(refusals)) {
		code := refusals[name]
		child := childKeyOf(name)
		g.refusesChild(name+" alone", child, nil, http.StatusUnauthorized, code)
		for _, place := range []string{"X-Api-Key", "X-Goog-Api-Key"} {
			g.refusesChild(name+" in Authorization, the parent in "+place, child, map[string]string{place: "client-agent"}, http.StatusUnauthorized, code)
			g.refusesChild("the parent in Authorization, "+name+" in "+place, "client-agent", map[string]string{place: child}, http.StatusUnauthorized, code)
		}
		for _, parameter := range []string{"key", "auth_token"} {
			if status, body := g.call(http.MethodPost, "/v1/messages?"+parameter+"="+child, "client-agent", claudeCall, nil); status != http.StatusUnauthorized || !strings.Contains(body, code) {
				t.Errorf("%s in ?%s: %d %s", name, parameter, status, body)
			}
		}
		for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/models", "/v1/budgets", "/v1/budgets/keys", "/v1beta/models", "/backend-api/codex/alpha/search", "/muse-code/models"} {
			method := http.MethodGet
			if strings.HasSuffix(path, "/responses") || strings.HasSuffix(path, "/completions") || strings.HasSuffix(path, "/search") {
				method = http.MethodPost
			}
			if status, body := g.call(method, path, "client-agent", "{}", map[string]string{"X-Api-Key": child}); status != http.StatusUnauthorized || !strings.Contains(body, code) {
				t.Errorf("%s on %s: %d %s", name, path, status, body)
			}
		}
	}
	g.refusesChild("two children", childKeyOf("known"), map[string]string{"X-Api-Key": childKeyOf("nobody")}, http.StatusUnauthorized, "child_key_unknown")
	if attempts() != tried {
		t.Error("a refused call went upstream")
	}
	g.mustCall("/v1/messages", childKeyOf("known"), claudeCall, map[string]string{"X-Api-Key": "client-long"})
	g.mustCall("/v1/messages", "client-long", claudeCall, map[string]string{"X-Api-Key": childKeyOf("known")})
	eventually(t, "both are the child's and its parent's", func() bool {
		return g.child("known").Get("tokens.input").Int() == 2000 && g.used("agent").Get("today.tokens.uncached").Int() == 2000
	}, func() string { return g.children("").Raw })
	if used := g.used("long").Get("today.tokens.uncached").Int(); used != 0 {
		t.Errorf("the other key in the request was charged %d", used)
	}

	g.putChild("ended", childTerms{})
	g.mustCall("/v1/messages", childKeyOf("ended"), claudeCall, nil)
	if _, answer := g.call(http.MethodPut, "/v1/budgets/keys/"+childKeyOf("known"), "client-agent", "{}", nil); strings.Contains(answer, secretOfChild("known")) {
		t.Errorf("the answer repeats the key: %s", answer)
	}
	g.end(syscall.SIGTERM)
	g.neverShows(files, secretOfChild("known"), secretOfChild("ended"), secretOfChild("expired"), secretOfChild("nobody"))
}

func TestOnlyTheParentsKeyManagesItsChildren(t *testing.T) {
	g, files, upstream, _ := gatewayWithChildren(t)
	g.putChild("a", childTerms{cap: "2.5", label: "first"})
	check := func(what, caller, id, key string, status int, code string) {
		t.Helper()
		got, answer := g.putChildAs(caller, id, key, childTerms{})
		if got != status || answer.Get("error.code").String() != code {
			t.Errorf("%s: %d %s, want %d %s", what, got, answer.Raw, status, code)
		}
	}
	check("a child", childKeyOf("a"), "a", childKeyOf("a"), http.StatusForbidden, "child_key_not_allowed")
	check("a key without may-have-children", "client-product", "z", childKeyOf("z"), http.StatusForbidden, "child_keys_not_allowed")
	check("the control key", "client-manager", "z", childKeyOf("z"), http.StatusForbidden, "child_keys_not_allowed")
	check("no key of ours", "client-nobody", "z", childKeyOf("z"), http.StatusUnauthorized, "")
	check("another parent's child", "client-long", "a", childKeyOf("a"), http.StatusNotFound, "not_found")
	check("another key for the id", "client-agent", "a", childKeyOf("b"), http.StatusConflict, "id_reused")
	check("another id for the key", "client-agent", "b", childKeyOf("a"), http.StatusConflict, "id_reused")
	for caller, code := range map[string]string{childKeyOf("a"): "child_key_not_allowed", "client-product": "child_keys_not_allowed"} {
		if status, answer := g.call(http.MethodGet, "/v1/budgets/keys", caller, "", nil); status != http.StatusForbidden || ojson.Get(answer, "error.code").String() != code {
			t.Errorf("a list for one that may not: %d %s", status, answer)
		}
	}
	if status, answer := g.call(http.MethodGet, "/v1/budgets/keys", "client-long", "", nil); status != http.StatusOK || ojson.Get(answer, "keys").Raw != "[]" {
		t.Errorf("another parent's list: %d %s", status, answer)
	}
	good := `{"key_sha256":"` + sha256Hex(childKeyOf("c")) + `","label":"","cap_usd":1,"expires_at":"2099-01-01T00:00:00Z","ended":false}`
	for what, change := range map[string][2]string{
		"no JSON":           {good, "x"},
		"another field":     {`"ended"`, `"more":1,"ended"`},
		"a short hash":      {sha256Hex(childKeyOf("c")), "abcd"},
		"the key itself":    {sha256Hex(childKeyOf("c")), childKeyOf("c")},
		"no cap":            {`"cap_usd":1,`, ""},
		"a cap below 0":     {`"cap_usd":1`, `"cap_usd":-0.01`},
		"a cap as text":     {`"cap_usd":1`, `"cap_usd":"1"`},
		"a cap too large":   {`"cap_usd":1`, `"cap_usd":1e999`},
		"no time":           {"2099-01-01T00:00:00Z", "tomorrow"},
		"no expiry":         {`"expires_at":"2099-01-01T00:00:00Z",`, ""},
		"after year 9999":   {"2099-01-01T00:00:00Z", "9999-12-31T23:59:59-01:00"},
		"nothing on ending": {`,"ended":false`, ""},
	} {
		status, answer := g.call(http.MethodPut, "/v1/budgets/keys/c", "client-agent", strings.Replace(good, change[0], change[1], 1), nil)
		if status != http.StatusBadRequest || ojson.Get(answer, "error.code").String() != "bad_request" || strings.Contains(answer, secretOfChild("c")) {
			t.Errorf("%s: %d %s", what, status, answer)
		}
	}
	for _, id := range []string{"a%20b", "a.b", strings.Repeat("x", 129), childKeyOf("c")} {
		if status, answer := g.call(http.MethodPut, "/v1/budgets/keys/"+id, "client-agent", good, nil); status != http.StatusBadRequest {
			t.Errorf("id %s: %d %s", id, status, answer)
		}
	}
	if status, answer := g.call(http.MethodPut, "/v1/budgets/keys/c", "client-agent", good, nil); status != http.StatusOK || answer != `{"id":"c","used_usd":0}` {
		t.Errorf("the good one: %d %s", status, answer)
	}
	first := g.child("a")
	if first.Get("label").String() != "first" || first.Get("cap_usd").Raw != "2.5" || first.Get("ended").Raw != "false" || first.Get("used_usd").Raw != "0" || first.Get("unpriced_models").Raw != "[]" || first.Get("refused").Raw != "0" {
		t.Errorf("a child as it is told: %s", first.Raw)
	}

	eventually(t, "the file watcher runs", func() bool { return strings.Contains(g.log.String(), "file watcher started") })
	files.write(t, upstream, files.block())
	eventually(t, "without may-have-children its child is unknown", func() bool {
		status, body := g.call(http.MethodPost, "/v1/messages", childKeyOf("a"), claudeCall, nil)
		return status == http.StatusUnauthorized && strings.Contains(body, "child_key_unknown")
	})
	files.write(t, upstream, "")
	eventually(t, "without a block nobody manages children", func() bool {
		return !g.status("client-agent").Get("enabled").Bool()
	})
	check("without a block", "client-agent", "a", childKeyOf("a"), http.StatusForbidden, "child_keys_not_allowed")
	g.refusesChild("without a block", childKeyOf("a"), map[string]string{"X-Api-Key": "client-agent"}, http.StatusUnauthorized, "child_key_unknown")
	files.write(t, upstream, files.blockWithChildren())
	eventually(t, "with the block back the child is known", func() bool {
		status, _ := g.call(http.MethodPost, "/v1/messages", childKeyOf("a"), claudeCall, nil)
		return status == http.StatusOK
	})
}

func TestAChildKeyIsAskedBeforeAClientSecretAndMakesNone(t *testing.T) {
	g, _, _, attempts := gatewayWithChildren(t)
	g.putChild("known", childTerms{})
	g.putChild("ended", childTerms{ended: true})
	status, _, secret := g.answer("/v1/realtime/client_secrets", "client-agent", `{"session":{"type":"realtime","model":"gpt-realtime-mini"}}`)
	if status != http.StatusOK || !strings.HasPrefix(secret.Get("value").String(), "ek_") {
		t.Fatalf("the parent gets no client secret: %d", status)
	}
	tried := attempts()
	for _, bearer := range []string{secret.Get("value").String(), "ek_made-up"} {
		for name, code := range map[string]string{"ended": "child_key_ended", "nobody": "child_key_unknown"} {
			for _, call := range []struct{ method, path string }{
				{http.MethodPost, "/v1/realtime"}, {http.MethodPost, "/v1/realtime/calls"}, {http.MethodGet, "/v1/realtime/calls/made-up"},
				{http.MethodGet, "/v1/realtime/translations"}, {http.MethodPost, "/v1/realtime/translations"}, {http.MethodPost, "/v1/realtime/client_secrets"},
			} {
				got, body := g.call(call.method, call.path, bearer, `{"sdp":"v=0"}`, map[string]string{"X-Api-Key": childKeyOf(name)})
				if got != http.StatusUnauthorized || ojson.Get(body, "error.code").String() != code {
					t.Errorf("%s beside a client secret on %s %s: %d %s", name, call.method, call.path, got, body)
				}
			}
			_, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/realtime?model=gpt-realtime&key="+childKeyOf(name), http.Header{"Authorization": {"Bearer " + bearer}})
			if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s beside a client secret on the websocket: %v %+v", name, err, response)
			}
		}
	}
	if attempts() != tried {
		t.Error("a refused call went upstream")
	}
	if got, body := g.call(http.MethodPost, "/v1/realtime/calls/made-up/hangup", "ek_made-up", "", map[string]string{"X-Api-Key": childKeyOf("known")}); got == http.StatusUnauthorized {
		t.Errorf("a known child beside a made-up client secret: %d %s", got, body)
	}
	if got, body := g.call(http.MethodGet, "/v1/realtime/translations", "ek_made-up", "", map[string]string{"X-Api-Key": childKeyOf("known")}); got == http.StatusUnauthorized {
		t.Errorf("a known child beside a made-up client secret: %d %s", got, body)
	}

	tried = attempts()
	for _, path := range []string{"/v1/realtime/client_secrets", "/v1/realtime/sessions", "/v1/realtime/translations/client_secrets"} {
		for _, header := range []map[string]string{{"Authorization": "Bearer " + childKeyOf("known")}, {"X-Api-Key": childKeyOf("known")}} {
			got, body := g.call(http.MethodPost, path, "client-agent", `{"session":{"type":"realtime","model":"gpt-realtime-mini"}}`, header)
			refusal := ojson.Get(body, "error")
			if got != http.StatusForbidden || refusal.Get("code").String() != "child_key_not_allowed" || refusal.Get("type").String() == "" || refusal.Get("message").String() == "" {
				t.Errorf("%s: %d %s", path, got, body)
			}
		}
	}
	if attempts() != tried {
		t.Error("a refused call went upstream")
	}
}

func TestAChildKeyOpensNoTunnel(t *testing.T) {
	g, _, _, _ := gatewayWithChildren(t)
	g.putChild("known", childTerms{})
	for name, want := range map[string]int{"known": http.StatusForbidden, "nobody": http.StatusUnauthorized} {
		for _, header := range []http.Header{
			{"Authorization": {"Bearer " + childKeyOf(name)}},
			{"Authorization": {"Bearer client-agent"}, "X-Api-Key": {childKeyOf(name)}},
		} {
			_, response, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/tunnel?role=server&uuid=u&name=n&type=default-server", header)
			if err == nil || response == nil || response.StatusCode != want {
				t.Errorf("%s: %v %+v", name, err, response)
			}
		}
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+g.address+"/v1/tunnel?role=server&uuid=u&name=n&type=default-server", http.Header{"Authorization": {"Bearer client-agent"}})
	if err != nil {
		t.Fatalf("its parent's key: %v", err)
	}
	_ = conn.Close()
}
