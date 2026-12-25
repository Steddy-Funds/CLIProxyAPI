package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestKeyBudgetViewEndsOnce(t *testing.T) {
	ended := 0
	view := NewView(nil, func() { ended++ })
	copied := view
	view.End()
	copied.End()
	view.End()
	if ended != 1 {
		t.Errorf("ended %d times", ended)
	}
	View{}.End()
	NewView(nil, nil).End()
}

func TestBudgetDeniedIsA429(t *testing.T) {
	var err error = &BudgetDenied{Key: "swarm", Provider: "claude", Reason: BudgetReasonPace}
	if status, ok := err.(cliproxyexecutor.StatusError); !ok || status.StatusCode() != 429 {
		t.Errorf("status: %v", err)
	}
}

func TestBudgetKeyTravelsInTheContext(t *testing.T) {
	ctx := context.Background()
	if name := BudgetKeyFromContext(ctx); name != "" {
		t.Errorf("name without one: %q", name)
	}
	if name := BudgetKeyFromContext(context.WithoutCancel(WithBudgetKey(ctx, "swarm"))); name != "swarm" {
		t.Errorf("name = %q", name)
	}
}
