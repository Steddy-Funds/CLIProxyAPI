package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestModelRoutingDefaultsAndThresholds(t *testing.T) {
	for _, tc := range []struct {
		name, settings    string
		low, recoverAbove float64
		resetSoon         time.Duration
	}{
		{"absent", "", 10, 15, 5 * time.Hour},
		{"explicit wins", "model-routing: {low-quota-percent: 3, recover-quota-percent: 5, reset-soon-hours: 1.5}", 3, 5, 90 * time.Minute},
		{"explicit zero", "model-routing: {low-quota-percent: 0, recover-quota-percent: 0, reset-soon-hours: 0}", 0, 0, 0},
		{"clamp bounds", "model-routing: {low-quota-percent: -1, recover-quota-percent: 104, reset-soon-hours: -1}", 0, 100, 0},
		{"recover below low", "model-routing: {low-quota-percent: 12.5, recover-quota-percent: 5}", 12.5, 12.5, 5 * time.Hour},
		{"implicit recover", "model-routing: {low-quota-percent: 30}", 30, 30, 5 * time.Hour},
		{"implicit low", "model-routing: {recover-quota-percent: 2}", 10, 10, 5 * time.Hour},
		{"non numeric", "model-routing: {low-quota-percent: .nan, reset-soon-hours: .nan}", 10, 15, 5 * time.Hour},
		{"at most a week", "model-routing: {reset-soon-hours: .inf}", 10, 15, 168 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte("config-version: 8\n" + tc.settings + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			low, recoverAbove := cfg.ModelRouting.QuotaThresholds()
			if cfg.ModelRouting.Enabled || low != tc.low || recoverAbove != tc.recoverAbove {
				t.Fatalf("enabled = %v, thresholds = %v/%v, want false and %v/%v", cfg.ModelRouting.Enabled, low, recoverAbove, tc.low, tc.recoverAbove)
			}
			if got := cfg.ModelRouting.ResetSoon(); got != tc.resetSoon {
				t.Fatalf("reset soon = %v, want %v", got, tc.resetSoon)
			}
		})
	}
}

func TestModelRoutingNormalizeRoutes(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte(`
model-routing:
  enabled: true
  routes:
    - model: "   "
    - model: GroK-test
    - model: grok-family/variant
    - model: "  Gemini-4-neon  "
      providers: [" GEMINI ", " ", XAi, vertex, gemini]
      fallbacks:
        - model: ""
        - model: grok
        - model: proxy/grok-test
        - model: Grok/alternate
        - model: disallowed
          providers: [xai]
        - model: " gpt-6.3-astra "
          providers: [xai, " Partner ", codex]
        - model: claude-opus-5-5
      except-keys: [" agents ", "", Agents, agents]
    - model: gemini-4-NEON
      providers: [other]
    - model: gpt-6-luna
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelRoute{
		{Model: "Gemini-4-neon", Providers: []string{"gemini", "vertex"}, Fallbacks: []ModelRouteTarget{
			{Model: "gpt-6.3-astra", Providers: []string{"partner", "codex"}},
			{Model: "claude-opus-5-5"},
		}, ExceptKeys: []string{"agents", "Agents"}},
		{Model: "gpt-6-luna"},
	}
	if !cfg.ModelRouting.Enabled || !reflect.DeepEqual(cfg.ModelRouting.Routes, want) {
		t.Fatalf("normalized routes = %#v, want %#v", cfg.ModelRouting, want)
	}
}

func TestModelRoutingV8SaveRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	const raw = `config-version: 8
server: {port: 8317}
# Model routing preferences
model-routing:
  enabled: true
  low-quota-percent: 9.5
  recover-quota-percent: 16
  reset-soon-hours: 6
  routes:
    - model: gemini-4-neon
      providers: [gemini, vertex]
      fallbacks:
        - model: gpt-6.3-astra
        - model: claude-opus-5-5
          providers: [claude]
      except-keys: [agents, long]
`
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port++
	for _, phase := range []string{"unrelated edit", "disable and reset", "explicit zero"} {
		switch phase {
		case "disable and reset":
			cfg.ModelRouting.Enabled = false
			cfg.ModelRouting.LowQuotaPercent = nil
			cfg.ModelRouting.RecoverQuotaPercent = nil
			cfg.ModelRouting.ResetSoonHours = nil
		case "explicit zero":
			cfg.ModelRouting.LowQuotaPercent = new(0.0)
			cfg.ModelRouting.RecoverQuotaPercent = new(0.0)
			cfg.ModelRouting.ResetSoonHours = new(0.0)
		}
		if errSave := SaveConfigPreserveComments(file, cfg); errSave != nil {
			t.Fatalf("%s: %v", phase, errSave)
		}
		data, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		if errValidate := ValidateV8Config(data); errValidate != nil {
			t.Fatal(errValidate)
		}
		saved, errParse := ParseConfigBytes(data)
		if errParse != nil {
			t.Fatal(errParse)
		}
		if !strings.Contains(string(data), "# Model routing preferences") || saved.Port != cfg.Port || !reflect.DeepEqual(saved.ModelRouting, cfg.ModelRouting) {
			t.Fatalf("%s: model routing did not round trip: %s", phase, data)
		}
	}
}

func TestModelRoutingSaveNewZeroThreshold(t *testing.T) {
	for _, want := range []ModelRoutingConfig{{LowQuotaPercent: new(0.0)}, {ResetSoonHours: new(0.0)}} {
		data, _, _, err := renderConfigSave([]byte("config-version: 8\n"), &Config{ModelRouting: want}, true)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := ParseConfigBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cfg.ModelRouting, want) {
			t.Fatalf("saved explicit zero as %#v: %s", cfg.ModelRouting, data)
		}
	}
}

func TestModelRoutingDisabledExampleChains(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "model-routing", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if errValidate := ValidateV8Config(data); errValidate != nil {
		t.Fatal(errValidate)
	}
	cfg, err := ParseConfigBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	opusHigh := ModelRouteTarget{Model: "claude-opus-5-5-high", Providers: []string{"antigravity"}}
	sonnetHigh := ModelRouteTarget{Model: "claude-sonnet-5-5-high", Providers: []string{"antigravity"}}
	neonFallbacks := []ModelRouteTarget{{Model: "gpt-6.3-astra"}, {Model: "claude-opus-5-5"}, opusHigh}
	want := []ModelRoute{
		{Model: "gemini-4-neon", Fallbacks: neonFallbacks, ExceptKeys: []string{"agents"}},
		{Model: "gemini-4-neon-xhigh", Fallbacks: neonFallbacks, ExceptKeys: []string{"agents"}},
		{Model: "gemini-3.8-flash-tiered", Fallbacks: []ModelRouteTarget{{Model: "claude-sonnet-5-5"}, sonnetHigh}},
		{Model: "gpt-6-luna", Fallbacks: []ModelRouteTarget{{Model: "claude-haiku-5-5"}, {Model: "gemini-3.8-flash-tiered"}}},
		{Model: "gpt-6.3-astra"},
		{Model: "claude-opus-5-5", Fallbacks: []ModelRouteTarget{opusHigh}},
		{Model: "claude-sonnet-5-5", Fallbacks: []ModelRouteTarget{sonnetHigh}},
	}
	if cfg.ModelRouting.Enabled || !reflect.DeepEqual(cfg.ModelRouting.Routes, want) {
		t.Fatalf("expected a disabled example with ordered routes, got %#v", cfg.ModelRouting)
	}
}
