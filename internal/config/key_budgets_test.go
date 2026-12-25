package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

const keyBudgetsGood = `key-budgets:
  enforce: off # comes last
  cushion-percent: 0
  rates-since: {claude: 2027-01-04T00:00Z}
  dashboard-url: "https://dash.example.com/#/logins"
  prices:
    example-model: {input: 3, output: 15}
  keys:
    - name: product
      mode: free
      guarantee:
        claude: {usd-per-day: 30, usd-per-week: 90}
    - {name: swarm, mode: limited, may-have-children: true}
    - {name: person, mode: free, subagents-as: swarm}
`

func parseKeyBudgets(t *testing.T, data string) *Config {
	t.Helper()
	cfg, err := ParseConfigBytes([]byte(data))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	return cfg
}

func TestKeyBudgetsDefaults(t *testing.T) {
	if cfg := parseKeyBudgets(t, "debug: true\n"); cfg.KeyBudgets != nil {
		t.Fatal("a config without the block has one")
	}
	if cfg := parseKeyBudgets(t, "key-budgets:\n"); cfg.KeyBudgets != nil {
		t.Fatal("a blank block is a block")
	}
	block := parseKeyBudgets(t, keyBudgetsGood).KeyBudgets
	if block == nil || block.Problem != "" || block.Validate() != nil {
		t.Fatalf("good block: %+v", block)
	}
	if block.Enforce != KeyBudgetEnforceOff || block.CushionPercent != 0 {
		t.Errorf("a setting in the block lost to its default: %q %v", block.Enforce, block.CushionPercent)
	}
	if block.HoldMargin != 1.5 || block.BurstHours != 12 || block.Spare.OpenHours != 3 || block.Spare.KeepHours != 2 ||
		block.Nitro.MinHoursToReset != 48 || block.AgentLimits.RedemptionsPerDay != 1 || block.Timezone != "America/New_York" ||
		block.CacheReadWeight != 1 || block.NamesFile != DefaultKeyBudgetNamesFile {
		t.Errorf("defaults: %+v", block)
	}
	if len(block.Keys) != 3 || block.Keys[0].Guarantee["claude"].USDPerWeek != 90 || block.Keys[2].SubagentsAs != "swarm" ||
		block.Keys[0].MayHaveChildren || !block.Keys[1].MayHaveChildren {
		t.Errorf("keys: %+v", block.Keys)
	}
	if price := block.Prices["example-model"]; price.Output == nil || *price.Output != 15 || price.CacheRead != nil {
		t.Errorf("price: %+v", price)
	}
	blank := parseKeyBudgets(t, "key-budgets:\n  hold-margin:\n  spare:\n    open-hours: 5\n").KeyBudgets
	if blank.Problem != "" || blank.HoldMargin != 1.5 || blank.Spare.OpenHours != 5 || blank.Spare.KeepHours != 2 {
		t.Errorf("blank setting: %+v", blank)
	}
}

func TestKeyBudgetsWrongBlockKeepsTheConfig(t *testing.T) {
	const secret = "s3cret-value"
	first := "keys: [{name: product, mode: free}"
	for name, block := range map[string]string{
		"a scalar":               secret,
		"a list":                 "[" + secret + "]",
		"unknown setting":        "{" + secret + ": 1}",
		"unknown nested setting": "{spare: {" + secret + ": 1}}",
		"unknown key setting":    "{keys: [{name: product, mode: free, " + secret + ": 1}]}",
		"text for a number":      "{hold-margin: " + secret + "}",
		"a map for a list":       "{keys: {" + secret + ": 1}}",
		"a list for a map":       "{prices: [" + secret + "]}",
		"a setting twice":        "{enforce: on, enforce: " + secret + "}",
		"a price twice":          "{prices: {" + secret + ": {input: 1}, " + secret + ": {input: 2}}}",
		"enforce":                "{enforce: " + secret + "}",
		"time zone":              "{timezone: " + secret + "}",
		"margin":                 "{hold-margin: 0.5}",
		"not a number":           "{hold-margin: .nan}",
		"infinite":               "{burst-hours: .inf}",
		"negative price":         "{prices: {" + secret + ": {input: -1}}}",
		"keep above open":        "{spare: {open-hours: 1}}",
		"change without a time":  "{rates-since: {claude: " + secret + "}}",
		"change without a zone":  "{rates-since: {" + secret + ": 2027-01-04T00:00:00}}",
		"change of nobody":       "{rates-since: {\"\": 2027-01-04T00:00Z}}",
		"change on a day":        "{rates-since: {" + secret + ": 2027-01-04}}",
		"mode":                   "{" + first + ", {name: " + secret + ", mode: " + secret + "}]}",
		"no mode":                "{keys: [{name: " + secret + "}]}",
		"no name":                "{keys: [{mode: free}]}",
		"name twice":             "{" + first + ", {name: product, mode: free}]}",
		"negative guarantee":     "{keys: [{name: product, mode: free, guarantee: {" + secret + ": {usd-per-day: -1}}}]}",
		"dashboard over http":    "{dashboard-url: 'http://" + secret + ".example.com'}",
		"dashboard with a user":  "{dashboard-url: 'https://" + secret + "@example.com'}",
		"dashboard, a password":  "{dashboard-url: 'https://a:" + secret + "@example.com'}",
		"dashboard with a query": "{dashboard-url: 'https://example.com/?key=" + secret + "'}",
		"dashboard, empty query": "{dashboard-url: 'https://" + secret + ".example.com/?'}",
		"dashboard, no host":     "{dashboard-url: 'https:///" + secret + "'}",
		"dashboard, no address":  "{dashboard-url: " + secret + "}",
		"dashboard, bad address": "{dashboard-url: 'https://exa mple.com/" + secret + "'}",
		"first key limited":      "{keys: [{name: " + secret + ", mode: limited}]}",
		"first key control":      "{keys: [{name: " + secret + ", mode: control}]}",
		"unnamed keys control":   "{" + first + ", {name: other, mode: control}]}",
		"first key spare":        "{keys: [{name: " + secret + ", mode: spare}]}",
		"subagents unlisted":     "{keys: [{name: product, mode: free, subagents-as: " + secret + "}]}",
		"subagents itself":       "{keys: [{name: product, mode: free, subagents-as: product}]}",
		"subagents chained":      "{" + first + ", {name: a, mode: free, subagents-as: b}, {name: b, mode: free, subagents-as: product}]}",
		"subagents control":      "{" + first + ", {name: a, mode: free, subagents-as: b}, {name: b, mode: control}]}",
		"control has children":   "{" + first + ", {name: a, mode: control, may-have-children: true}]}",
		"unnamed keys' children": "{" + first + ", {name: other, mode: free, may-have-children: true}]}",
		"children neither way":   "{keys: [{name: product, mode: free, may-have-children: " + secret + "}]}",
		"control has subagents":  "{" + first + ", {name: a, mode: control, subagents-as: product}]}",
	} {
		t.Run(name, func(t *testing.T) {
			for _, layout := range []string{"", "config-version: 8\n"} {
				data := layout + "debug: true\nkey-budgets: " + block + "\nws-auth: false\n"
				if layout != "" {
					data = strings.Replace(data, "debug: true\n", "", 1)
					data = strings.Replace(data, "ws-auth: false\n", "requests:\n  passthrough-headers: true\n", 1)
				}
				cfg := parseKeyBudgets(t, data)
				if layout == "" && (!cfg.Debug || cfg.WebsocketAuth) || layout != "" && !cfg.PassthroughHeaders {
					t.Fatalf("the settings around the block are lost: %q", data)
				}
				if cfg.KeyBudgets == nil || cfg.KeyBudgets.Problem == "" {
					t.Fatalf("no problem for %q", data)
				}
				if problem := cfg.KeyBudgets.Validate().Error(); strings.Contains(problem, secret) {
					t.Errorf("the problem shows a value: %s", problem)
				}
				err := ValidateV8Config([]byte("config-version: 8\nkey-budgets: " + block + "\n"))
				if err == nil {
					t.Error("saving accepts the block")
				} else if strings.Contains(err.Error(), secret) {
					t.Errorf("the refusal to save shows a value: %v", err)
				}
			}
		})
	}
	if err := ValidateV8Config([]byte("config-version: 8\n" + keyBudgetsGood)); err != nil {
		t.Errorf("saving refuses a good block: %v", err)
	}
}

func TestKeyBudgetsRatesSince(t *testing.T) {
	want := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	for _, text := range []string{"2027-01-04T00:00Z", "2027-01-04T00:00:00Z", `"2027-01-04T00:00:00Z"`, "2027-01-03T19:00:00-05:00", `"2027-01-03T19:00-05:00"`} {
		block := parseKeyBudgets(t, "key-budgets:\n  rates-since: {claude: "+text+"}\n").KeyBudgets
		if got := block.RatesCountFrom("claude"); block.Problem != "" || got != want {
			t.Errorf("%s: %v %s", text, got, block.Problem)
		}
		if got := block.RatesCountFrom("codex"); !got.IsZero() {
			t.Errorf("%s: a time for a provider that has none: %v", text, got)
		}
	}
	named := parseKeyBudgets(t, "key-budgets:\n  rates-since: {' Claude': 2027-01-04T00:00Z}\n").KeyBudgets
	if got := named.RatesCountFrom("claude"); named.Problem != "" || got != want {
		t.Errorf("a name in another case: %v %s", got, named.Problem)
	}
	blank := parseKeyBudgets(t, "key-budgets:\n  rates-since: {claude: }\n").KeyBudgets
	if got := blank.RatesCountFrom("claude"); blank.Problem != "" || !got.IsZero() {
		t.Errorf("a blank time: %v %s", got, blank.Problem)
	}
}

func TestTheDashboardsAddress(t *testing.T) {
	for _, address := range []string{"", "https://dash.example.com", "https://dash.example.com:8443/panel/#/logins?tab=all"} {
		block := parseKeyBudgets(t, "key-budgets: {dashboard-url: '"+address+"'}\n").KeyBudgets
		if block.Problem != "" || block.DashboardURL != address {
			t.Errorf("%q: %q %s", address, block.DashboardURL, block.Problem)
		}
	}
}

func TestKeyBudgetsSurviveASave(t *testing.T) {
	for name, block := range map[string]string{
		"good":  keyBudgetsGood,
		"wrong": "key-budgets:\n  hold-margin: 0 # too low\n  unknown: [1, {a: b}]\n",
		"alias": "key-budgets:\n  keys:\n    - &first {name: product, mode: free}\n  spare: {open-hours: 0, keep-hours: 0}\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("debug: false\n"+block), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Debug = true
			if err = SaveConfigPreserveComments(path, cfg.CloneForRuntime()); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			again, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("%v\n%s", err, saved)
			}
			if !again.Debug || (again.KeyBudgets.Problem == "") != (cfg.KeyBudgets.Problem == "") {
				t.Fatalf("after the save: %+v\n%s", again.KeyBudgets, saved)
			}
			if name != "wrong" && !again.KeyBudgets.SameSettings(cfg.KeyBudgets) {
				t.Fatalf("the block changed:\n%s", saved)
			}
			for _, comment := range []string{"# comes last", "# too low"} {
				if strings.Contains(block, comment) && !strings.Contains(string(saved), comment) {
					t.Errorf("lost the comment %q:\n%s", comment, saved)
				}
			}
			if name == "wrong" && !strings.Contains(string(saved), "- a: b\n") {
				t.Errorf("the wrong block lost a setting:\n%s", saved)
			}
		})
	}
}

func TestKeyBudgetsSameSettings(t *testing.T) {
	a := parseKeyBudgets(t, keyBudgetsGood).KeyBudgets
	b := parseKeyBudgets(t, strings.Replace(keyBudgetsGood, " # comes last", "\n\n", 1)).KeyBudgets
	if !a.SameSettings(b) {
		t.Error("a comment counts as a change")
	}
	b.Keys[1].Mode = KeyBudgetModeSpare
	if a.SameSettings(b) || a.SameSettings(nil) || !(*KeyBudgetsConfig)(nil).SameSettings(nil) {
		t.Error("a change doesn't count")
	}
}

func TestKeyBudgetsStayOutOfConfigJSON(t *testing.T) {
	data, err := json.Marshal(parseKeyBudgets(t, keyBudgetsGood))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"key-budgets", "swarm", "example-model"} {
		if strings.Contains(string(data), leak) {
			t.Errorf("the config's JSON has %q", leak)
		}
	}
}
