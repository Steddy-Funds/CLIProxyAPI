package auth

import (
	"context"
	"strings"
	"testing"
)

func TestEachTurnOfAConnectionEndsItsOwnCall(t *testing.T) {
	for name, test := range map[string]struct{ events, underWay string }{
		"one after another":                         {"create started ended create started ended", ""},
		"the second waits behind the first":         {"create started create ended", "2"},
		"a steer waits for its response":            {"create started steer ended", "2"},
		"a steer's response runs":                   {"create started steer ended started", "2"},
		"a steer's response ended":                  {"create started steer ended started ended", ""},
		"two steers lead to one response":           {"create started steer steer ended started ended", ""},
		"a steer and the create that goes on":       {"create started steer ended create started ended", ""},
		"a steer behind a waiting create":           {"create started create steer ended started ended", "3"},
		"a steer that failed":                       {"create started create steer steer-failed", "1 2"},
		"the provider refuses the waiting create":   {"create started steer create refused", "1 2"},
		"the gateway answers the last one itself":   {"create started create create here", "1 2"},
		"a response nobody admitted":                {"create started ended started", ""},
		"a response that never ended":               {"create started create started", "2"},
		"more ends than turns":                      {"create started ended ended refused steer-failed here create", "2"},
		"the client's side ends nothing by itself":  {"create started create to-the-client", "1 2"},
		"no executor tells":                         {"create to-the-client", ""},
		"the connection closes":                     {"create started create steer close", ""},
		"a turn admitted while the connection ends": {"create started close create", ""},
	} {
		t.Run(name, func(t *testing.T) {
			turns, underWay := &childTurns{}, map[int]bool{}
			var admitted int
			for _, event := range strings.Fields(test.events) {
				switch event {
				case "create", "steer":
					admitted++
					number := admitted
					underWay[number] = true
					ctx, call := WithChildCall(context.Background(), "child-1")
					call.end = func() { delete(underWay, number) }
					if event == "steer" {
						ThisTurnSteers(ctx)
					}
					turns.admitted(call)
				case "started":
					turns.Started()
				case "ended":
					turns.Ended()
				case "refused":
					turns.Refused()
				case "steer-failed":
					turns.SteerFailed()
				case "here":
					turns.AnsweredHere()
				case "to-the-client":
					turns.endedOnTheWayToTheClient()
				case "close":
					turns.close()
				}
			}
			var left []string
			for number := 1; number <= admitted; number++ {
				if underWay[number] {
					left = append(left, string(rune('0'+number)))
				}
			}
			if got := strings.Join(left, " "); got != test.underWay {
				t.Errorf("under way %q, want %q", got, test.underWay)
			}
		})
	}
}
