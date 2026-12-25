package usagehistory

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
)

func geminiAnswer(buckets ...string) reply {
	return reply{status: 200, body: `{"groups":[{"buckets":[` + strings.Join(buckets, ",") + `]}]}`}
}

func bucket(id, window string, left float64, resetsAt time.Time) string {
	return fmt.Sprintf(`{"bucketId":%q,"window":%q,"remainingFraction":%v,"resetTime":%q}`, id, window, left, resetsAt.Format(time.RFC3339))
}

func gemini(login keybudget.LoginLevels) string {
	return text(keybudget.LoginLevels{Levels: login.GeminiLevels})
}

func TestTheGeminiWindowsTravelBesideTheLevels(t *testing.T) {
	week, soon := t0.Add(72*time.Hour), t0.Add(3*time.Hour)
	w := newWorld(login("antigravity", "a"))
	dir := t.TempDir()
	p := w.open(t, dir)
	expect := func(when string, p *poller, want string) {
		t.Helper()
		got := levelOf(t, p, "a")
		if gemini(got) != want {
			t.Errorf("%s: %q, want %q", when, gemini(got), want)
		}
		if len(got.Levels) != 0 || !got.RefilledAt.IsZero() {
			t.Errorf("%s: the budgets get %q, refilled at %v", when, text(got), got.RefilledAt)
		}
	}
	expect("before the first read", p, "")

	w.replies["a"] = geminiAnswer(bucket("gemini-weekly", "weekly", 0.25, week), bucket("gemini-5h", "5h", 0.5, soon),
		bucket("3p-weekly", "weekly", 0, week), bucket("3p-5h", "5h", 0, soon))
	w.tick(p, 0)
	expect("read", p, "5h=50@0515 7d=75@0812")
	if got := levelOf(t, p, "a"); !got.ReadAt.Equal(t0) {
		t.Errorf("read at %v, want %v", got.ReadAt, t0)
	}
	expect("after a restart", w.open(t, dir), "5h=50@0515 7d=75@0812")

	w.replies["a"] = geminiAnswer(bucket("gemini-weekly", "weekly", 0.9, week.Add(48*time.Hour)))
	w.tick(p, 5*time.Minute)
	expect("refilled before its reset, without a 5-hour window", p, "7d=10@1012")

	w.replies["a"] = geminiAnswer(bucket("3p-weekly", "weekly", 0.9, week))
	w.tick(p, 5*time.Minute)
	expect("an answer without Gemini", p, "")

	w.auths[0].Metadata["email"] = "other@example.com"
	expect("another account", p, "")
}

func TestOnlyAntigravityHasGeminiWindows(t *testing.T) {
	w := newWorld(login("claude", "a"))
	w.replies["a"] = claudeWindows("22", t0.Add(72*time.Hour), "7", t0.Add(3*time.Hour))
	p := w.open(t, t.TempDir())
	w.tick(p, 0)
	if got := levelOf(t, p, "a"); gemini(got) != "" || text(got) != "5h=7@0515 7d=22@0812" {
		t.Errorf("levels %q, Gemini %q", text(got), gemini(got))
	}
}
