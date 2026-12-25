package keybudget

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func testBlock(namesFile string) *config.KeyBudgetsConfig {
	block := config.DefaultKeyBudgetsConfig()
	block.NamesFile = namesFile
	block.Keys = []config.KeyBudgetKey{
		{Name: "product", Mode: config.KeyBudgetModeFree},
		{Name: "agent", Mode: config.KeyBudgetModeFree, SubagentsAs: "swarm"},
		{Name: "swarm", Mode: config.KeyBudgetModeLimited},
		{Name: "manager", Mode: config.KeyBudgetModeControl},
	}
	return &block
}

func budgetsFor(t testing.TB, deps Deps, names map[string]string) *Budgets {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key-names.json")
	writeNames(t, path, names)
	budgets := newBudgets(deps, storeOn(openStore(t)), func() time.Time { return testNow })
	budgets.Apply(testBlock(path))
	t.Cleanup(func() { budgets.Shutdown(context.Background()) })
	return budgets
}

func statusOf(t *testing.T, budgets *Budgets, caller string) ojson.Result {
	t.Helper()
	encoded, err := json.Marshal(budgets.Report(caller))
	if err != nil {
		t.Fatal(err)
	}
	return ojson.ParseBytes(encoded)
}

func problemCodes(budgets *Budgets) string {
	var codes []string
	for _, problem := range budgets.problems.list() {
		codes = append(codes, problem.Code)
	}
	return strings.Join(codes, " ")
}

func TestWithoutABlockNothingIsCountedNamedOrRefused(t *testing.T) {
	off := newBudgets(Deps{}, storeOn(nil), time.Now)
	off.Apply(nil)
	for name, budgets := range map[string]*Budgets{"nil": nil, "off": off} {
		budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", Detail: usage.Detail{InputTokens: 1}})
		if settled := budgets.Settle("k", http.Header{}, nil); settled != (Settled{}) {
			t.Errorf("%s: settled %+v", name, settled)
		}
		if got := statusOf(t, budgets, "x").Raw; got != `{"version":1,"enabled":false}` {
			t.Errorf("%s: %s", name, got)
		}
		budgets.SetLevels(nil)
		budgets.Shutdown(context.Background())
	}
	if off.ledger.Sum(Filter{}, time.Now()).Calls != 0 || off.stop != nil {
		t.Error("budgets that are off counted a call or started a goroutine")
	}
}

func TestBadBlockKeepsTheLastGoodOne(t *testing.T) {
	bad := testBlock("/nowhere")
	bad.Keys[0].Mode = config.KeyBudgetModeLimited

	atBoot := newBudgets(Deps{}, storeOn(nil), func() time.Time { return testNow })
	atBoot.Apply(bad)
	if status := statusOf(t, atBoot, "x"); status.Get("enabled").Bool() || status.Get("problems.0.code").String() != ProblemBadBlock {
		t.Errorf("at boot: %s", status.Raw)
	}

	budgets := budgetsFor(t, Deps{}, map[string]string{"key-one": "manager"})
	budgets.Apply(bad)
	if status := statusOf(t, budgets, "x"); !status.Get("enabled").Bool() || status.Get("problems.0.code").String() != ProblemBadBlock {
		t.Errorf("on reload: %s", status.Raw)
	}
	if !budgets.Settle("key-one", http.Header{}, nil).Control {
		t.Error("the last good block isn't in force")
	}
	budgets.Apply(testBlock(budgets.state.Load().block.NamesFile))
	if codes := problemCodes(budgets); codes != "" {
		t.Errorf("after a good block: %s", codes)
	}
}

func TestSettleNamesTheKeyAndItsSubagents(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, map[string]string{"k1": "product", "k2": "agent", "k3": "manager", "k4": "unlisted"})
	spawned := http.Header{"X-Claude-Code-Agent-Id": {"a1"}}
	frame := []byte(`{"client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"}}`)
	for name, test := range map[string]struct {
		principal string
		header    http.Header
		frame     []byte
		want      Settled
	}{
		"its own call":                     {"k2", nil, nil, Settled{Key: "agent"}},
		"its sub-agent's":                  {"k2", spawned, nil, Settled{Key: "swarm"}},
		"its sub-agent's by the frame":     {"k2", nil, frame, Settled{Key: "swarm"}},
		"a sub-agent of a key without one": {"k1", spawned, frame, Settled{Key: "product"}},
		"a control key's":                  {"k3", spawned, frame, Settled{Key: "manager", Control: true}},
		"a named key the block hasn't":     {"k4", nil, nil, Settled{Key: "unlisted"}},
		"a key without a name":             {"nobody", nil, nil, Settled{Key: OtherKey}},
		"no key":                           {"", nil, nil, Settled{Key: OtherKey}},
	} {
		if got := budgets.Settle(test.principal, test.header, test.frame); got != test.want {
			t.Errorf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

func TestAControlKeysSubagentsMakeNoCallsEither(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, map[string]string{"k3": "manager"})
	manager := budgets.state.Load().keys["manager"]
	manager.SubagentsAs = "swarm"
	budgets.state.Load().keys["manager"] = manager
	if got := budgets.Settle("k3", http.Header{"X-Claude-Code-Agent-Id": {"a1"}}, nil); got != (Settled{Key: "manager", Control: true}) {
		t.Errorf("%+v", got)
	}
}

func TestNamesFileTroubleServesEveryKey(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, map[string]string{"k1": "product"})
	path := budgets.state.Load().block.NamesFile

	writeNames(t, path, map[string]string{"k1": "renamed", "k2": "second"})
	budgets.tick(context.Background())
	if got := budgets.Settle("k1", nil, nil).Key; got != "renamed" {
		t.Errorf("a changed file isn't read: %s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	budgets.tick(context.Background())
	if got := budgets.Settle("k1", nil, nil).Key; got != "renamed" || problemCodes(budgets) != ProblemNamesMissing {
		t.Errorf("a file that went away: %s, problems %q", got, problemCodes(budgets))
	}

	missing := newBudgets(Deps{}, storeOn(openStore(t)), func() time.Time { return testNow })
	missing.Apply(testBlock(filepath.Join(t.TempDir(), "none.json")))
	defer missing.Shutdown(context.Background())
	if got := missing.Settle("k1", nil, nil); got != (Settled{}) || problemCodes(missing) != ProblemNamesMissing {
		t.Errorf("a file that never was: %+v, problems %q", got, problemCodes(missing))
	}
	writeNames(t, missing.state.Load().block.NamesFile, map[string]string{"k1": "product"})
	missing.tick(context.Background())
	if got := missing.Settle("k1", nil, nil).Key; got != "product" || problemCodes(missing) != "" {
		t.Errorf("once it is there: %s, problems %q", got, problemCodes(missing))
	}
	if got := missing.Settle("k2", nil, nil).Key; got != OtherKey {
		t.Errorf("a key the file doesn't have: %q", got)
	}
}

func TestStoreTroubleOnlyShowsAsAProblem(t *testing.T) {
	client := openStore(t)
	var storeErr error
	store := NewKV(func() (kvstore.KVClient, bool, error) { return client, true, storeErr })
	budgets := newBudgets(Deps{}, store, func() time.Time { return testNow })
	budgets.state.Store(&state{block: testBlock(""), zone: time.UTC})
	record := usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: usage.Detail{InputTokens: 1000}}

	storeErr = errors.New("kv.db is damaged")
	budgets.HandleUsage(context.Background(), record)
	budgets.flush(context.Background())
	if codes := problemCodes(budgets); codes != ProblemLedgerNotLoaded || budgets.ledger.Sum(Filter{}, testNow).Calls != 1 {
		t.Errorf("unreadable store: %q", codes)
	}
	storeErr, client.setErr = nil, errors.New("disk full")
	budgets.flush(context.Background())
	if codes := problemCodes(budgets); codes != ProblemLedgerNotSaved {
		t.Errorf("store that can't be written: %q", codes)
	}
	client.setErr = nil
	budgets.flush(context.Background())
	if codes := problemCodes(budgets); codes != "" || len(client.sets) != 1 {
		t.Errorf("store that is back: %q, wrote %v", codes, client.sets)
	}
}

func TestPanicInBudgetCodeStaysInside(t *testing.T) {
	budgets := budgetsFor(t, Deps{ProviderOf: func(string) string { panic("boom") }}, nil)
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", AuthID: "x", Detail: usage.Detail{InputTokens: 1}})
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", Detail: usage.Detail{InputTokens: 1}})
	if codes := problemCodes(budgets); codes != ProblemInternal || budgets.ledger.Sum(Filter{}, testNow).Calls != 1 {
		t.Errorf("problems %q, %+v", codes, budgets.ledger.Sum(Filter{}, testNow))
	}
	budgets.state.Store(&state{keys: map[string]config.KeyBudgetKey{OtherKey: {}}})
	if settled := budgets.Settle("k", nil, nil); settled.Control {
		t.Errorf("settled %+v", settled)
	}
}

func TestShutdownWritesTheLastRecords(t *testing.T) {
	client := openStore(t)
	path := filepath.Join(t.TempDir(), "names.json")
	writeNames(t, path, nil)
	record := usage.Record{Provider: "claude", Model: "claude-opus-5-5", Detail: usage.Detail{InputTokens: 1000}}
	for run := range 3 {
		budgets := newBudgets(Deps{}, storeOn(client), func() time.Time { return testNow })
		budgets.Apply(testBlock(path))
		budgets.HandleUsage(context.Background(), record)
		budgets.Shutdown(context.Background())
		if calls := budgets.ledger.Sum(Filter{}, testNow).Calls; calls != int64(run+1) {
			t.Errorf("run %d: %d calls", run, calls)
		}
	}
}

func TestTodayBeginsAtMidnightInTheBlocksZone(t *testing.T) {
	for name, test := range map[string]struct{ now, midnight string }{
		"winter":                    {"2026-12-24T04:30:00Z", "2026-12-23T05:00:00Z"},
		"the day the clock goes on": {"2026-03-08T20:00:00Z", "2026-03-08T05:00:00Z"},
		"the day it goes back":      {"2026-11-01T20:00:00Z", "2026-11-01T04:00:00Z"},
	} {
		now, _ := time.Parse(time.RFC3339, test.now)
		midnight, _ := time.Parse(time.RFC3339, test.midnight)
		budgets := newBudgets(Deps{}, storeOn(nil), func() time.Time { return now })
		zone, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		budgets.state.Store(&state{block: testBlock(""), zone: zone})
		budgets.ledger.Add(use("swarm", "claude", "1", midnight), million(1))
		budgets.ledger.Add(use("swarm", "claude", "1", midnight.Add(-time.Second)), million(10))
		status := statusOf(t, budgets, "swarm")
		if today, week := status.Get("keys.0.today.calls").Int(), status.Get("keys.0.week.calls").Int(); today != 1 || week != 11 {
			t.Errorf("%s: today %d, week %d", name, today, week)
		}
	}
}

func TestReaderSeesItsOwnLineAndTheManagerAll(t *testing.T) {
	budgets := budgetsFor(t, Deps{Enabled: func(id string) bool { return id != "auth-off" }}, map[string]string{"k1": "product", "k2": "swarm", "k5": "named-only"})
	budgets.SetLevels([]LoginLevels{
		{AuthID: "auth-on", Index: "i1", Provider: "claude", Masked: "a…@example.com", ReadAt: testNow, Levels: []Level{{Window: Window5h, Used: 90}, {Window: Window7d, Used: 22, ResetsAt: testNow.Add(time.Hour)}}},
		{AuthID: "auth-off", Index: "i2", Provider: "claude", Masked: "b…@example.com", ReadAt: testNow.Add(-2 * time.Hour)},
	})
	budgets.ledger.Add(use("swarm", "claude", "i1", testNow), Tokens{Calls: 1, Output: 1000})
	budgets.ledger.Add(use("product", "codex", "i3", testNow), Tokens{Calls: 7, Output: 1000})
	budgets.ledger.Add(EntryKey{Hour: hourOf(testNow), Key: "product", Provider: "codex", Model: "made-up-model"}, Tokens{Calls: 1})

	reader := statusOf(t, budgets, "swarm")
	if keys := reader.Get("keys.#.key").Raw; keys != `["swarm"]` || reader.Get("you.role").String() != RoleReader {
		t.Errorf("a reader sees %s as %s", keys, reader.Get("you").Raw)
	}
	if strings.Contains(reader.Raw, "example.com") || reader.Get("providers.#.logins").Raw != "[]" || strings.Contains(reader.Raw, `"i1"`) || strings.Contains(reader.Get("keys").Raw, "product") {
		t.Errorf("a reader sees logins or another key: %s", reader.Raw)
	}
	if usd := reader.Get("keys.0.by_provider.claude.today_usd").Float(); usd <= 0 || usd != reader.Get("keys.0.week.usd").Float() {
		t.Errorf("dollars: %s", reader.Get("keys").Raw)
	}

	manager := statusOf(t, budgets, "manager")
	if keys := manager.Get("keys.#.key").Raw; keys != `["product","agent","swarm","manager","named-only"]` || manager.Get("you.role").String() != RoleManager {
		t.Errorf("the manager sees %s", keys)
	}
	if got := manager.Get(`unpriced_models`).Raw; got != `["made-up-model"]` {
		t.Errorf("unpriced: %s", got)
	}
	logins := manager.Get(`providers.#(provider=="claude").logins`)
	if logins.Get("#.enabled").Raw != `[true,false]` || logins.Get("0.used_percent").Float() != 22 || logins.Get("1.used_percent").Type != ojson.Null || logins.Get("0.usd_per_percent").Type != ojson.Null {
		t.Errorf("logins: %s", logins.Raw)
	}
	if manager.Get("levels_stale").Bool() || strings.Contains(manager.Raw, "auth-o") {
		t.Errorf("status: %s", manager.Raw)
	}
	for _, field := range []string{"limits", "agent_bounds", "changes"} {
		if manager.Get(field).Raw != "null" {
			t.Errorf("%s is not computed yet and says %s", field, manager.Get(field).Raw)
		}
	}
}

func TestLevelsAreAsOldAsTheOldestEnabledLoginWithAWindow(t *testing.T) {
	week := []Level{{Window: Window7d, Used: 22}}
	minutesAgo := func(minutes int) time.Time { return testNow.Add(-time.Duration(minutes) * time.Minute) }
	fresh := LoginLevels{AuthID: "fresh", Provider: "antigravity", ReadAt: minutesAgo(1), Levels: week}
	stale := LoginLevels{AuthID: "stale", Provider: "claude", ReadAt: minutesAgo(61), Levels: week}
	for name, test := range map[string]struct {
		readings []LoginLevels
		readAt   any
		stale    any
	}{
		"a fresh login doesn't hide a stale one": {[]LoginLevels{fresh, stale}, minutesAgo(61).Format(time.RFC3339), true},
		"a disabled login doesn't count":         {[]LoginLevels{fresh, {AuthID: "off", ReadAt: minutesAgo(500), Levels: week}}, minutesAgo(1).Format(time.RFC3339), false},
		"a login without a window doesn't count": {[]LoginLevels{fresh, {AuthID: "windowless", ReadAt: minutesAgo(500)}}, minutesAgo(1).Format(time.RFC3339), false},
		"no login counts":                        {[]LoginLevels{{AuthID: "off", ReadAt: testNow, Levels: week}}, nil, nil},
	} {
		budgets := budgetsFor(t, Deps{Enabled: func(id string) bool { return id != "off" }}, nil)
		budgets.SetLevels(test.readings)
		status := statusOf(t, budgets, "manager")
		if status.Get("levels_read_at").Value() != test.readAt || status.Get("levels_stale").Value() != test.stale {
			t.Errorf("%s: read at %s, stale %s", name, status.Get("levels_read_at").Raw, status.Get("levels_stale").Raw)
		}
	}
}

func TestNoKeyHashOrBlockValueInLogsOrAnswers(t *testing.T) {
	var logged bytes.Buffer
	previousOut, previousLevel := log.StandardLogger().Out, log.GetLevel()
	log.SetOutput(&logged)
	log.SetLevel(log.TraceLevel)
	defer func() { log.SetOutput(previousOut); log.SetLevel(previousLevel) }()

	const secret = "sk-marker-91c2"
	budgets := budgetsFor(t, Deps{ProviderOf: func(string) string { panic("no login") }}, map[string]string{"k": "product"})
	budgets.Settle(secret, http.Header{"X-Codex-Turn-Metadata": {secret}}, []byte(secret))
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", APIKey: secret, Source: secret, Model: "m", Detail: usage.Detail{InputTokens: 1}})
	budgets.HandleUsage(context.Background(), usage.Record{Provider: "claude", APIKey: secret, AuthID: secret, Source: secret, Detail: usage.Detail{InputTokens: 1}})
	bad := testBlock("/" + secret)
	bad.Enforce = secret
	budgets.Apply(bad)
	budgets.Apply(testBlock("/" + secret))
	budgets.tick(context.Background())

	var answers strings.Builder
	for _, caller := range []string{OtherKey, "manager"} {
		answers.WriteString(statusOf(t, budgets, caller).Raw)
	}
	for where, text := range map[string]string{"log": logged.String(), "answer": answers.String()} {
		if strings.Contains(text, secret) || strings.Contains(text, hashOf(secret)) || strings.Contains(text, hashOf("k")) {
			t.Errorf("%s: %s", where, text)
		}
	}
	if logged.Len() == 0 {
		t.Error("nothing was logged, so nothing was checked")
	}
}

func TestAuthIDThatIsAnEmailIsNeitherStoredLoggedNorShown(t *testing.T) {
	var logged bytes.Buffer
	previousOut, previousLevel := log.StandardLogger().Out, log.GetLevel()
	log.SetOutput(&logged)
	log.SetLevel(log.TraceLevel)
	defer func() { log.SetOutput(previousOut); log.SetLevel(previousLevel) }()

	const authID = "claude-someone@example.com.json"
	client := openStore(t)
	names := filepath.Join(t.TempDir(), "names.json")
	writeNames(t, names, nil)
	panics := false
	budgets := newBudgets(Deps{ProviderOf: func(id string) string {
		if panics {
			panic("no login " + id)
		}
		return "claude"
	}}, storeOn(client), func() time.Time { return testNow })
	budgets.Apply(testBlock(names))
	budgets.SetLevels([]LoginLevels{{AuthID: authID, Index: "i1", Provider: "claude", Masked: "s…@example.com", ReadAt: testNow}})
	record := usage.Record{Provider: "claude", AuthID: authID, Source: "someone@example.com", Model: "claude-opus-5-5", Detail: usage.Detail{InputTokens: 1}}
	budgets.HandleUsage(context.Background(), record)
	if entries := budgets.ledger.hours[hourOf(testNow)].lines.rows; len(entries) != 1 {
		t.Fatalf("%d entries", len(entries))
	} else {
		for _, entry := range entries {
			if login := budgets.ledger.texts[entry.of.login]; login != "" {
				t.Errorf("a record without an index is booked on the login %q", login)
			}
		}
	}
	record.AuthIndex = "i1"
	budgets.HandleUsage(context.Background(), record)
	panics = true
	budgets.HandleUsage(context.Background(), record)
	manager := statusOf(t, budgets, "manager").Raw
	budgets.Shutdown(context.Background())

	stored := strings.Join(client.sets, " ")
	for _, key := range client.sets {
		value, _, err := client.KVGet(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		stored += " " + string(value)
	}
	if !strings.Contains(stored, "i1") || !strings.Contains(logged.String(), "internal error") || !strings.Contains(manager, ProblemInternal) {
		t.Fatalf("nothing to check: stored %q, logged %q", stored, logged.String())
	}
	for where, text := range map[string]string{"store": stored, "log": logged.String(), "answer": manager} {
		if strings.Contains(text, "someone") {
			t.Errorf("%s: %s", where, text)
		}
	}
}

func TestOtherPartsValuesAreWrittenThoughTheLedgerIsNotRead(t *testing.T) {
	client := openStore(t)
	client.getErr = func(key string) error {
		if strings.HasPrefix(key, storePrefix+"hour:") {
			return errors.New("disk trouble")
		}
		return nil
	}
	budgets := newBudgets(Deps{}, storeOn(client), func() time.Time { return testNow })
	budgets.store.Save("spare", 1, 0)
	budgets.flush(context.Background())
	if len(client.sets) != 1 || client.sets[0] != storePrefix+"spare" {
		t.Errorf("wrote %v", client.sets)
	}
}

func TestBlocksCacheReadWeightAppliesAtOnceAndLeavesTheStatusAlone(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, nil)
	budgets.ledger.Add(use("swarm", "claude", "1", testNow), Tokens{Calls: 1, CacheRead: 1_000_000})
	before := budgets.ledger.Sum(Filter{}, testNow)
	shown := statusOf(t, budgets, "swarm").Get("keys").Raw
	block := testBlock(budgets.state.Load().block.NamesFile)
	block.CacheReadWeight = 0.5
	budgets.Apply(block)
	after := budgets.ledger.Sum(Filter{}, testNow)
	if before.USD <= 0 || before.USD != before.MeterUSD || after.USD != before.USD || !closeTo(after.MeterUSD, before.USD/2) {
		t.Errorf("before %+v, after %+v", before, after)
	}
	if now := statusOf(t, budgets, "swarm").Get("keys").Raw; now != shown {
		t.Errorf("the status changed from %s to %s", shown, now)
	}
}

func BenchmarkWhatACallWaitsFor(b *testing.B) {
	names := make(map[string]string, 50)
	for i := range 50 {
		names[fmt.Sprintf("k%d", i)] = fmt.Sprintf("name-%d", i)
	}
	names["agent-key"] = "agent"
	budgets := budgetsFor(b, Deps{}, names)
	turnMetadata := `"client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"}`
	input := `"input":[{"role":"user","content":"` + strings.Repeat("a line of text\\n", 1_400_000/16) + `"}]`
	for name, call := range map[string]struct {
		header http.Header
		frame  []byte
	}{
		"http":                    {http.Header{"X-Claude-Code-Agent-Id": {"a1"}}, nil},
		"websocket, 1.4 MB frame": {http.Header{}, []byte(`{"type":"response.create",` + input + `,` + turnMetadata + `}`)},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if budgets.Settle("agent-key", call.header, call.frame).Key != "swarm" {
					b.Fatal("the mark isn't seen")
				}
			}
		})
	}
}
