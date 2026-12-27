package cliproxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestGoogleQuotaWithOnlyAnAbsoluteReset(t *testing.T) {
	const model = "gemini-4-neon-high"
	until := func(opens time.Time) string {
		return fmt.Sprintf(googleRefusal, googleSaysNoQuota, "QUOTA_EXHAUSTED", fmt.Sprintf(`,"quotaResetTimeStamp":%q`, opens.UTC().Format(time.RFC3339Nano)), "")
	}
	t.Run("Codex", func(t *testing.T) {
		t.Parallel()
		g := startGoogleGateway(t, noRoutes, until)
		g.checkCodexPaths("Antigravity", []pathCall{onGoogle(codexCalls[0]), onGoogle(codexCalls[1])})
		frame := turn(t, g.websocket("/v1/responses", "client-agent"), onGoogle(pathCall{body: websocketTurn}).body)
		g.checkUsedUpOnCodex("Antigravity", frame.Get("headers.Retry-After").String(), frame.Get("error"))
		if g.calls.Load() != 1 {
			t.Errorf("%d attempts reached Google", g.calls.Load())
		}
	})
	t.Run("agy", func(t *testing.T) {
		t.Parallel()
		g := startGoogleGateway(t, fromVariantToLow, until)
		calls := onGeminiPaths(model)
		if first := g.refusedAs(agyUserAgent, calls[0]); first.status != http.StatusTooManyRequests {
			t.Fatal(first)
		}
		g.checkOnlyAgyIsTold(http.StatusTooManyRequests, g.usedUp("Antigravity", "antigravity", model), calls)
		if g.calls.Load() != 2 {
			t.Errorf("%d attempts reached Google, want one per variant", g.calls.Load())
		}
	})
}
