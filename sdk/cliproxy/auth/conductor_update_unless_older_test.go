package auth

import (
	"context"
	"testing"
)

func TestUpdateUnlessOlder(t *testing.T) {
	for _, tc := range []struct {
		name            string
		older           uint64
		unversioned     bool
		registeredAgain bool
		taken           bool
	}{
		{name: "the current generation", taken: true},
		{name: "one generation older", older: 1},
		{name: "without a generation", unversioned: true, taken: true},
		{name: "from before the login was registered again", registeredAgain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			if _, err := manager.Register(context.Background(), &Auth{ID: "one", Provider: "claude", Metadata: map[string]any{"type": "claude"}}); err != nil {
				t.Fatal(err)
			}
			current, _, err := manager.Modify(context.Background(), "one", 0, func(auth *Auth) error {
				auth.Label = "current"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			incoming := current.Clone()
			incoming.Label = "incoming"
			incoming.Generation -= tc.older
			if tc.unversioned {
				incoming.Generation = 0
			}
			if tc.registeredAgain {
				if current, err = manager.Register(context.Background(), &Auth{ID: "one", Label: "current", Provider: "claude", Metadata: map[string]any{"type": "claude"}}); err != nil {
					t.Fatal(err)
				}
				if incoming.Generation <= current.Generation {
					t.Fatalf("generation %d has to be above %d", incoming.Generation, current.Generation)
				}
			}
			answer, err := manager.UpdateUnlessOlder(context.Background(), incoming)
			if err != nil {
				t.Fatal(err)
			}
			stored, _ := manager.GetByID("one")
			want, generation := "current", current.Generation
			if tc.taken {
				want, generation = "incoming", current.Generation+1
			}
			if answer.Label != want || stored.Label != want || stored.Generation != generation {
				t.Errorf("answer %q, stored %q at generation %d, want %q at %d", answer.Label, stored.Label, stored.Generation, want, generation)
			}
		})
	}
	if answer, err := NewManager(nil, nil, nil).UpdateUnlessOlder(context.Background(), &Auth{ID: "unknown"}); answer != nil || err != nil {
		t.Errorf("an unknown login: %v %v", answer, err)
	}
}
