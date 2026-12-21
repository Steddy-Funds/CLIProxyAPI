package registry

import (
	"slices"
	"testing"
)

func TestClaude56DefaultCatalogAndRefresh(t *testing.T) {
	original := getModels()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	for _, source := range []string{embeddedCatalogSource, ""} {
		if _, err := generalCatalogUpdater.publishFromSource(source, embeddedModelsJSON); err != nil {
			t.Fatal(err)
		}
		for _, family := range []string{"claude-opus-", "claude-sonnet-"} {
			if findStaticModel(GetClaudeModels(), family+"5-5") == nil {
				t.Fatalf("lost existing %s5-5", family)
			}
			id := family + "5-6"
			m := findStaticModel(GetClaudeModels(), id)
			if m == nil || m.OwnedBy != "anthropic" || m.Type != "claude" || m.ContextLength != 1000000 || m.MaxCompletionTokens != 128000 || m.NativeCapabilities == nil || m.NativeCapabilities.WebSearch == nil || !*m.NativeCapabilities.WebSearch {
				t.Fatalf("invalid %s: %+v", id, m)
			}
			if th := m.Thinking; th == nil || !th.DynamicAllowed || th.ZeroAllowed || th.DisableType != "" || !slices.Equal(th.Levels, []string{"low", "medium", "high", "xhigh", "max"}) {
				t.Fatalf("invalid %s thinking: %+v", id, th)
			}
			for _, level := range []string{"low", "medium", "high"} {
				variant := id + "-" + level
				info := LookupStaticModelInfoByChannel(variant, "antigravity")
				if info == nil || info.Name != variant || info.Type != "antigravity" || info.Thinking == nil || !slices.Contains(info.Thinking.Levels, level) {
					t.Fatalf("invalid variant %s: %+v", variant, info)
				}
				if LookupStaticModelInfoByChannel(variant, "claude") != nil {
					t.Fatalf("Antigravity variant %s leaked into native definitions", variant)
				}
			}
		}
	}

	const raw = `{"claude":[{"id":"claude-opus-5-6","display_name":"upstream"}]}`
	if _, err := generalCatalogUpdater.publishFromSource("", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if got := GetClaudeModels(); len(got) != 2 || got[0].DisplayName != "upstream" {
		t.Fatalf("expected upstream definition and missing sibling, got %+v", got)
	}
	if _, err := generalCatalogUpdater.publishFromSource("/custom.json", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if len(GetClaudeModels()) != 1 || len(GetAntigravityModels()) != 0 {
		t.Fatal("added defaults to a custom catalog")
	}
}
