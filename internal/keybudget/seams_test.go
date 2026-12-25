package keybudget

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A part that is missing must refuse nobody but spare keys, and must not claim that
// it kept something.
func TestMissingNeighboursAreTheOpenSide(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	n := Neighbours{}.OrNone()
	if n.Controls.LimitsOn(now) || n.Controls.Spare("claude", now) || n.Controls.Mode("swarm", now) != config.KeyBudgetModeFree {
		t.Error("missing controls limit a key, or open spare")
	}
	if n.Pots.Pot("claude", now).Known || n.Ledger.Sum(Filter{}, now).Calls != 0 || n.Rates.Check("claude").Ready {
		t.Error("a missing part knows something")
	}
	if n.Store.SaveNow(context.Background(), "seq", 1, 0) == nil {
		t.Error("a missing store says the value is on disk")
	}
	n.Feed.Add(Event{})

	listed := NoControls{Keys: []config.KeyBudgetKey{{Name: "swarm", Mode: config.KeyBudgetModeLimited}}}
	if (Neighbours{Controls: listed}).OrNone().Controls.Mode("swarm", now) != config.KeyBudgetModeLimited {
		t.Error("the file's mode is lost")
	}
}
