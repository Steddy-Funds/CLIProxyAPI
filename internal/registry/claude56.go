package registry

import "strings"

// The official catalog is fetched on startup and replaces the embedded file.
// Fill only missing definitions so a newer upstream entry takes precedence.
func addClaude56Defaults(data *staticModelsJSON) {
	for _, entry := range []struct{ family, description string }{
		{"Opus", "For long-running agentic coding and knowledge work"},
		{"Sonnet", "The best combination of speed and intelligence"},
	} {
		family := entry.family
		id := "claude-" + strings.ToLower(family) + "-5-6"
		name := "Claude " + family + " 5.6"
		if findStaticModel(data.Claude, id) == nil {
			data.Claude = append(data.Claude, &ModelInfo{
				ID: id, Object: "model", Created: 1797811200, OwnedBy: "anthropic", Type: "claude",
				DisplayName: name, Description: entry.description,
				ContextLength: 1000000, MaxCompletionTokens: 128000,
				NativeCapabilities: &NativeCapabilities{WebSearch: new(true)},
				// Adaptive thinking is always on. Omitted effort uses Claude's medium default.
				Thinking:                 &ThinkingSupport{DynamicAllowed: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}},
				SupportedInputModalities: []string{"text", "image"}, SupportedOutputModalities: []string{"text"},
			})
		}
		// Antigravity filters these descriptors against each login's catalog.
		for _, effort := range []string{"Low", "Medium", "High"} {
			variant := id + "-" + strings.ToLower(effort)
			if findStaticModel(data.Antigravity, variant) != nil {
				continue
			}
			label := name + " (" + effort + ")"
			data.Antigravity = append(data.Antigravity, &ModelInfo{
				ID: variant, Name: variant, Object: "model", OwnedBy: "antigravity", Type: "antigravity",
				DisplayName: label, Description: label,
				ContextLength: 1000000, MaxCompletionTokens: 128000,
				Thinking:                 &ThinkingSupport{Min: 1024, Max: 64000, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}},
				SupportedInputModalities: []string{"text", "image"}, SupportedOutputModalities: []string{"text"},
			})
		}
	}
}
