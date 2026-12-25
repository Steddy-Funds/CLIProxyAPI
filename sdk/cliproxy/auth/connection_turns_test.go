package auth

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestEachTurnOfAConnectionEndsItsOwnCallAndReservation(t *testing.T) {
	for name, test := range map[string]struct{ events, underWay string }{
		"one after another":                         {"create started ended create started ended", ""},
		"the second waits behind the first":         {"create started create ended", "2"},
		"a steer waits for its response":            {"create started steer ended", "2"},
		"a steer's response runs":                   {"create started steer ended started", "2"},
		"a steer's response ended":                  {"create started steer ended started ended", ""},
		"two steers lead to one response":           {"create started steer steer accepted accepted ended started ended", ""},
		"a steer sent after the accepted one":       {"create started steer accepted ended steer started ended", "3"},
		"steers whose acceptance never came":        {"create started steer steer ended started ended", "3"},
		"a turn on its way when a response starts":  {"create started steer accepted ended steer-unsent started", "2 3"},
		"that turn answered by the gateway":         {"create started steer accepted ended steer-unsent started here", "2"},
		"that turn sent and led to a response":      {"create started steer accepted ended steer-unsent started sent accepted ended started", "3"},
		"the later of two steers fails":             {"create started steer accepted steer steer-failed ended started", "2"},
		"an accepted steer fails":                   {"create started steer accepted accepted-steer-failed", "1"},
		"an accepted steer fails before a new one":  {"create started steer accepted steer accepted steer accepted-steer-failed ended started ended", "4"},
		"the only accepted steer fails":             {"create started steer accepted steer accepted-steer-failed", "1 3"},
		"a steer fails after its response started":  {"create started steer accepted ended started steer accepted-steer-failed", "2 3"},
		"a steer and the create that goes on":       {"create started steer ended create started ended", ""},
		"a steer behind a waiting create":           {"create started create steer ended started ended", "3"},
		"a steer that failed":                       {"create started create steer steer-failed", "1 2"},
		"the provider refuses the waiting create":   {"create started steer create refused", "1 2"},
		"the gateway answers the last one itself":   {"create started create create-unsent here", "1 2"},
		"a response nobody admitted":                {"create started ended started", ""},
		"a response that never ended":               {"create started create started", "2"},
		"more ends than turns":                      {"create started ended ended refused accepted steer-failed sent here create", "2"},
		"the client's side ends nothing by itself":  {"create started create to-the-client", "1 2"},
		"no executor tells":                         {"create to-the-client", ""},
		"the connection closes":                     {"create started create steer create-unsent close", ""},
		"a turn admitted while the connection ends": {"create started close create", ""},
	} {
		t.Run(name, func(t *testing.T) {
			turns, underWay, reserved := &connectionTurns{}, map[int]bool{}, map[int]bool{}
			var admitted int
			for _, event := range strings.Fields(test.events) {
				switch event {
				case "create", "steer", "create-unsent", "steer-unsent":
					admitted++
					number := admitted
					underWay[number], reserved[number] = true, true
					_, call := WithChildCall(context.Background(), "child-1")
					call.end = func() { delete(underWay, number) }
					turn := &admittedTurn{child: call, steers: strings.HasPrefix(event, "steer")}
					turn.reserve(NewView(nil, func() { delete(reserved, number) }))
					turns.admitted(turn)
					if !strings.HasSuffix(event, "-unsent") {
						turns.Sent()
					}
				case "sent":
					turns.Sent()
				case "started":
					turns.Started(t.Context())
				case "accepted":
					turns.SteerAccepted()
				case "ended":
					turns.Ended()
				case "refused":
					turns.Refused()
				case "steer-failed":
					turns.SteerFailed(false)
				case "accepted-steer-failed":
					turns.SteerFailed(true)
				case "here":
					turns.AnsweredHere()
				case "to-the-client":
					turns.endedOnTheWayToTheClient()
				case "close":
					turns.close()
				}
			}
			for what, left := range map[string]map[int]bool{"under way": underWay, "reserved": reserved} {
				if got := strings.Trim(fmt.Sprint(slices.Sorted(maps.Keys(left))), "[]"); got != test.underWay {
					t.Errorf("%s %q, want %q", what, got, test.underWay)
				}
			}
		})
	}
}

func TestAResponseReportsItsUseToTheCallItRunsOn(t *testing.T) {
	turns := &connectionTurns{}
	for range 2 {
		_, call := WithChildCall(t.Context(), "child-1")
		turns.admitted(&admittedTurn{child: call})
		turns.Sent()
		if turn := turns.Started(t.Context()); childCallFrom(turn) != call {
			t.Error("the response doesn't run on the call it was admitted as")
		}
	}
	if turn := turns.Started(t.Context()); childCallFrom(turn) != nil {
		t.Error("a response nobody admitted runs on another one's call")
	}
}

func TestAReservationMadeAgainForTheSameTurnTakesTheFirstOnesPlace(t *testing.T) {
	var ended []string
	reservation := func(name string) View { return NewView(nil, func() { ended = append(ended, name) }) }
	turn := &admittedTurn{}
	first := reservation("first")
	turn.reserve(first)
	turn.reserve(first)
	if len(ended) != 0 {
		t.Errorf("ended %v by reserving the same again", ended)
	}
	turn.reserve(reservation("second"))
	if !slices.Equal(ended, []string{"first"}) {
		t.Errorf("ended %v once the turn asks again", ended)
	}
	turn.end()
	turn.reserve(reservation("too late"))
	if !slices.Equal(ended, []string{"first", "second", "too late"}) {
		t.Errorf("ended %v after the turn", ended)
	}
}

func TestAConnectionWithoutAChildRunsItsResponsesOnItsOwnContext(t *testing.T) {
	turns := &connectionTurns{}
	turns.admitted(&admittedTurn{})
	turns.Sent()
	if turn := turns.Started(t.Context()); turn != t.Context() {
		t.Error("the response of a key without a child doesn't run on the connection's context")
	}
}
