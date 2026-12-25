package cliproxy

import (
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

func TestGatewayShowsAReaderWhatEachPoolHasLeftOfTheWeek(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	t.Parallel()
	week, soon := time.Now().Add(72*time.Hour).UTC().Truncate(time.Second), time.Now().Add(3*time.Hour).UTC().Truncate(time.Second)
	fake := fakeProvidersBehindAProxy(t)
	fake.claudeUsed.Store(20)
	fake.codexUsed.Store(100)
	fake.instead = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != antigravity.QuotaSummaryPath {
			fake.answer(w, r)
			return
		}
		fake.usageReads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"groups":[{"buckets":[
			{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.75,"resetTime":%[1]q},
			{"bucketId":"gemini-5h","window":"5h","remainingFraction":0,"resetTime":%[2]q},
			{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.1,"resetTime":%[2]q}]}]}`, week.Format(time.RFC3339), soon.Format(time.RFC3339))
	}
	keysOnly, _ := fakeUpstream(t)
	files := gatewayIn(t, keysOnly, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "bert@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "dora@example.com", fake.proxyURL, true)
	files.addLogin(t, "codex", "carl@example.com", fake.proxyURL, false)
	files.addLogin(t, "antigravity", "emma@example.com", fake.proxyURL, false)
	files.setInLogin(t, "antigravity-emma@example.com.json", "project_id", "made-up-project")
	files.write(t, keysOnly, files.block()+fmt.Sprintf(`observability:
  usage:
    history: {enabled: true, dir: %s}
`, filepath.Join(files.dir, "history")))
	g := files.start(t)

	weekOf := func(key, provider, field string) string {
		return g.status(key).Get(`providers.#(provider=="` + provider + `").week.` + field).Raw
	}
	shown := func() string { return g.status("client-product").Raw + "\n" + g.log.String() }
	eventually(t, "every login is read", func() bool {
		return weekOf("client-product", "claude", "read") == "2" && weekOf("client-product", "codex", "read") == "1" && weekOf("client-product", "antigravity", "read") == "1"
	}, shown)
	readsBefore := fake.usageReads.Load()
	for _, key := range []string{"client-product", "client-agent", "client-manager"} {
		for field, want := range map[string]string{
			"claude left_percent": "80", "claude logins": "2", "claude used_up_until": "null",
			"codex left_percent": "0", "codex logins": "1",
			"antigravity left_percent": "75", "antigravity logins": "1",
			"antigravity next_reset_at": `"` + week.Format(time.RFC3339) + `"`, "antigravity used_up_until": `"` + soon.Format(time.RFC3339) + `"`,
		} {
			provider, name, _ := strings.Cut(field, " ")
			if got := weekOf(key, provider, name); got != want {
				t.Errorf("%s sees %s as %s, want %s", key, field, got, want)
			}
		}
		if next, until := weekOf(key, "codex", "next_reset_at"), weekOf(key, "codex", "used_up_until"); next == "null" || next != until {
			t.Errorf("%s sees a used-up Codex login reset at %s and used up until %s", key, next, until)
		}
	}
	if reads := fake.usageReads.Load(); reads != readsBefore {
		t.Errorf("showing the week made %d reads upstream", reads-readsBefore)
	}

	manager, reader := g.status("client-manager"), g.status("client-product").Raw
	private := []string{"example.com", "@", "…", "anna", "bert", "carl", "dora", "emma", "made-up", `"index"`}
	for _, provider := range manager.Get("providers").Array() {
		for _, login := range provider.Get("logins").Array() {
			private = append(private, login.Get("index").String(), login.Get("login").String())
		}
	}
	if len(private) != 20 {
		t.Fatalf("the manager sees other logins than the five: %s", manager.Raw)
	}
	for _, word := range private {
		if word == "" || strings.Contains(reader, word) {
			t.Errorf("a reader sees %q in %s", word, reader)
		}
	}
	if used := g.login("antigravity", "e…@example.com").Get("used_percent").Raw; used != "null" {
		t.Errorf("the budgets see an Antigravity login as %s used", used)
	}
}
