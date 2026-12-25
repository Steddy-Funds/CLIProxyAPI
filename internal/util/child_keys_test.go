package util

import (
	"strings"
	"testing"
)

func TestChildKeysAreHiddenWholeWhereverTheyStand(t *testing.T) {
	key := ChildKeyPrefix + strings.Repeat("a1", 16)
	for text, want := range map[string]string{
		"/v1/models/" + key + "?a=1":            "/v1/models/[key]?a=1",
		`{"k":"` + key + `","l":"` + key + `"}`: `{"k":"[key]","l":"[key]"}`,
		key + "ff":                              "[key]",
		key[:20]:                                "[key]",
		"sk-other":                              "sk-other",
		ChildKeyPrefix:                          ChildKeyPrefix,
	} {
		if got := HideChildKeys(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}
