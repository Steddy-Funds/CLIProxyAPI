package cliproxy

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestAClientKeyInAChangeIsNeitherKeptNorToldNorLogged(t *testing.T) {
	t.Parallel()
	const (
		unnamedKey = "Zm9MarkerKeyThatIsMadeUpAndHasNoPrefix0001"
		namedKey   = "client-agent"
		ordinaryID = "mcp:launch:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	e := startEnforcedGateway(t, "on", "limited", percentUsedWithAFullPot)
	e.files.edit(t, "client-long]", "client-long, "+unnamedKey+"]")
	eventually(t, "the added key is a client key", func() bool {
		status, _ := e.call(http.MethodGet, "/v1/budgets", unnamedKey, "", nil)
		return status == http.StatusOK
	})
	ask := func(fields map[string]any) (int, ojson.Result) {
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		status, _, answer := e.answer("/v1/budgets/changes", "client-manager", string(body))
		return status, answer
	}
	events := func() ojson.Result {
		_, body := e.call(http.MethodGet, "/v1/budgets/events?limit=500", "client-manager", "", nil)
		return ojson.Parse(body).Get("events")
	}
	for i, text := range []struct{ given, want string }{
		{unnamedKey, "[key]"},
		{"a wave with " + unnamedKey + " for tonight", "a wave with [key] for tonight"},
		{`("` + unnamedKey + `"), key=` + unnamedKey + ".", `("[key]"), key=[key].`},
		{"thread:" + namedKey + ", " + unnamedKey, "thread:[key], [key]"},
		{ordinaryID, ordinaryID},
	} {
		id := fmt.Sprint("on-", i)
		status, answer := ask(map[string]any{"id": id, "op": "limits", "state": "on", "reason": text.given, "thread": text.given})
		if change := answer.Get("change"); status != http.StatusOK || change.Get("reason").String() != text.want || change.Get("thread").String() != text.want {
			t.Errorf("%q: %d %s", text.want, status, answer.Raw)
		}
		told := func() ojson.Result { return events().Get(`#(id=="change-` + id + `").detail.change`) }
		eventually(t, "the change is told", func() bool { return told().Exists() }, func() string { return events().Raw })
		if told().Get("reason").String() != text.want || told().Get("thread").String() != text.want {
			t.Errorf("%q is told as %s", text.want, told().Raw)
		}

		const pastEveryBound = 1000
		thread := fmt.Sprintf("refused-%d %s", i, text.given)
		wantThread := fmt.Sprintf("refused-%d %s", i, text.want)
		refused := map[string]any{"id": "no-" + id, "op": "extra", "usd": pastEveryBound, "minutes": 60, "reason": text.given, "thread": thread}
		if status, answer = ask(refused); status != http.StatusUnprocessableEntity {
			t.Errorf("past the bound: %d %s", status, answer.Raw)
		}
		refused["not_a_field"], refused["thread"] = true, "malformed "+thread
		if status, answer = ask(refused); status != http.StatusBadRequest {
			t.Errorf("not a change: %d %s", status, answer.Raw)
		}
		for _, want := range []string{wantThread, "malformed " + wantThread} {
			eventually(t, "the refusal is told with "+want, func() bool {
				for _, event := range events().Array() {
					if event.Get("kind").String() == "change_refused" && event.Get("detail.thread").String() == want {
						return true
					}
				}
				return false
			}, func() string { return events().Raw })
		}
	}
	for _, key := range []string{unnamedKey, namedKey} {
		if status, answer := ask(map[string]any{"id": "wave-" + key, "op": "limits", "state": "on", "reason": "made up", "thread": "made up"}); status != http.StatusBadRequest || strings.Contains(answer.Raw, key) {
			t.Errorf("an id with a key: %d %s", status, answer.Raw)
		}
	}

	shown := events().Raw + e.status("client-manager").Raw
	e.end(syscall.SIGTERM)
	written := map[string]string{"the answers": shown, "the log": e.log.String()}
	err := filepath.WalkDir(e.files.dir, func(path string, entry fs.DirEntry, err error) error {
		if itsOwnConfig := strings.HasPrefix(path, e.files.config); err != nil || entry.IsDir() || itsOwnConfig {
			return err
		}
		content, err := os.ReadFile(path)
		written[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(written[filepath.Join(e.files.dir, "kv.db")], ordinaryID) {
		t.Error("the changes aren't in the store that was searched")
	}
	for where, text := range written {
		for _, key := range []string{unnamedKey, namedKey} {
			if strings.Contains(text, key) {
				t.Errorf("%s holds the key %s", where, key)
			}
		}
	}
	e.checkLog()
}
