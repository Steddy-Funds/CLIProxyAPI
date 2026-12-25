package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestClaude56ForcedToolChoiceBecomesAuto(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-6[1m]", "claude-sonnet-5-6-20261221", "claude-opus-5-6(high)"} {
		doc := ojson.NewDoc([]byte(`{"tool_choice":{"type":"tool","name":"lookup"}}`))
		if !NormalizeClaudeToolChoiceDoc("claude", model, doc) || doc.Get("tool_choice.type").String() != "auto" || doc.Get("tool_choice.name").Exists() {
			t.Errorf("%s: forced tool choice stays: %s", model, doc.String())
		}
	}
	doc := ojson.NewDoc([]byte(`{"tool_choice":{"type":"tool","name":"lookup"}}`))
	if NormalizeClaudeToolChoiceDoc("claude", "claude-opus-5-60", doc) {
		t.Error("claude-opus-5-60 is taken for 5.6")
	}
}
