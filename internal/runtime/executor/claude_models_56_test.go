package executor

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

func TestClaude56RequestCapabilities(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-6[1m]", "claude-sonnet-5-6-20261221"} {
		t.Run(model, func(t *testing.T) {
			betas := claudeCodeCLIBetas([]byte(`{"model":"`+model+`"}`), nil, false)
			for _, beta := range []string{claudePerTurnControlBeta, claudeMidConvToolChangesBeta, claudeThinkingBindingBeta, claudeEffortBeta} {
				if !strings.Contains(betas, beta) {
					t.Errorf("missing %s in %s", beta, betas)
				}
			}
			if !claudeModelUsesProgressDisplay(model) || !claudeThinkingTypeAcceptsBlockBinding(model, "adaptive") {
				t.Fatal("missing adaptive thinking capabilities")
			}
			for _, mode := range []string{"enabled", "between_tools", "disabled"} {
				if claudeThinkingTypeAcceptsBlockBinding(model, mode) {
					t.Errorf("unexpected binding for %s", mode)
				}
			}
			doc := ojson.NewDoc([]byte(`{"tool_choice":{"type":"tool","name":"lookup"}}`))
			helps.NormalizeClaudeToolChoiceDoc("claude", model, doc)
			if doc.Get("tool_choice.type").String() != "auto" || doc.Get("tool_choice.name").Exists() {
				t.Fatal("forced tool choice was not normalized")
			}
		})
	}
	for _, model := range []string{"claude-opus-5-60", "claude-sonnet-5-5", "claude-haiku-5-6"} {
		if isClaude56Model(model) {
			t.Errorf("incorrect 5.6 match for %s", model)
		}
	}
}
