package keybudget

import (
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

// The names are a contract with the readers of /v1/budgets, and null means that
// there is no value.
func TestStatusWritesWhatItLacksAsNull(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 123, time.FixedZone("", -5*3600))
	data, err := json.Marshal(Status{
		Version: StatusVersion, Enabled: true, Now: *At(now), LevelsReadAt: At(time.Time{}),
		Providers: []ProviderStatus{{Provider: "claude"}, {Provider: "codex", Logins: []LoginStatus{}}},
		Keys:      []KeyStatus{{Key: "swarm"}},
		Events:    []Event{},
	})
	if err != nil {
		t.Fatal(err)
	}
	const usage = `{"calls":0,"usd":0,"tokens":{"uncached":0,"cache_read":0,"cache_write_5m":0,"cache_write_1h":0,"output":0,"unclassified":0}}`
	const provider = `"enforcing":null,"error_check":null,"pace_usd_per_hour":null,"pot":null,"spare":null`
	want := `{"version":1,"enabled":true,"now":"2026-12-25T17:00:00Z","levels_read_at":null,"levels_stale":null,` +
		`"you":{"key":"","role":""},"enforce":"","usd_basis":"","prices_at":null,"unpriced_models":null,"limits":null,"agent_bounds":null,` +
		`"providers":[{"provider":"claude",` + provider + `},{"provider":"codex",` + provider + `,"logins":[]}],` +
		`"keys":[{"key":"swarm","mode":"","mode_in_file":"","mode_until":null,"set_by_thread":null,"reason":null,` +
		`"today":` + usage + `,"week":` + usage + `,"by_provider":null,"guarantee":null,"refused":null}],` +
		`"changes":null,"events":[],"next":"","problems":null}`
	if string(data) != want {
		t.Errorf("got  %s\nwant %s", data, want)
	}
	if data, err = json.Marshal(Disabled{Version: StatusVersion}); err != nil || string(data) != `{"version":1,"enabled":false}` {
		t.Errorf("disabled: %s %v", data, err)
	}
	if data, err = json.Marshal(LoginStatus{}); err != nil || strings.Count(string(data), "null") != 7 || !strings.Contains(string(data), `"enabled":false`) {
		t.Errorf("login: %s %v", data, err)
	}
}
