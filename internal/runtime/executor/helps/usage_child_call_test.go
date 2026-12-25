package helps

import (
	"context"
	"errors"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestAChildsCallHearsWhenEveryAttemptIsReported(t *testing.T) {
	ctx, _ := cliproxyauth.WithChildCall(context.Background(), "child-1")
	failed, served := NewUsageReporter(ctx, "claude", "made-up", nil), NewUsageReporter(ctx, "claude", "made-up", nil)
	reported := false
	cliproxyauth.WhenUseIsReported(ctx, func() { reported = true })
	failed.PublishFailure(ctx, errors.New("made up"))
	failed.EnsurePublished(ctx)
	if reported {
		t.Error("the second attempt isn't reported yet")
	}
	served.Publish(ctx, usage.Detail{InputTokens: 1})
	if !reported {
		t.Error("both attempts are reported")
	}
}
