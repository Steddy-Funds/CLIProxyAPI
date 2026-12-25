package keybudget

import (
	"strings"
	"testing"
)

func TestAClientKeyInATextIsHiddenAndNothingElse(t *testing.T) {
	const (
		key      = "Zm9MarkerKeyThatIsMadeUpAndHasNoPrefix0001"
		longer   = key + "Longer"
		overlaps = "Prefix0001AndGoesOn"
		withSign = "made-up.key/with+signs="
		launched = "mcp:launch:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	control := NewControl(Neighbours{}, ControlDeps{})
	if text := control.hideSecrets(key); text != key {
		t.Errorf("without client keys: %q", text)
	}
	control.HideClientKeys([]string{key, " " + longer + " ", "", overlaps, withSign, key})
	for text, want := range map[string]string{
		key:                               "[key]",
		"with " + key + " for tonight":    "with [key] for tonight",
		"(" + key + "), \"" + key + "\".": "([key]), \"[key]\".",
		"key=" + key + ";":                "key=[key];",
		"thread:" + key + "%3A1":          "thread:[key]%3A1",
		"glued" + key + "to more":         "glued[key]to more",
		"é" + key + "é":                   "é[key]é",
		longer:                            "[key]",
		key + "AndGoesOn":                 "[key]",
		"a " + withSign + " b":            "a [key] b",
		key + "@example.com":              "[key]@example.com",
		"sk-made-up-vendor-key " + key:    "[key] [key]",
		launched:                          launched,
		strings.ToLower(key):              strings.ToLower(key),
		key[1:]:                           key[1:],
		"":                                "",
	} {
		if got := control.hideSecrets(text); got != want {
			t.Errorf("%q becomes %q, want %q", text, got, want)
		}
	}
	control.HideClientKeys(nil)
	if text := control.hideSecrets(key); text != key {
		t.Errorf("a key that is configured no more: %q", text)
	}
}

func TestATextThatIsTooLongIsDroppedAndNotSearched(t *testing.T) {
	const key = "Zm9MarkerKeyThatIsMadeUpAndHasNoPrefix0001"
	control := NewControl(Neighbours{}, ControlDeps{})
	control.HideClientKeys([]string{key})
	most := len([]rune("é " + key))
	if text := control.textToKeep("é "+key, most); text != "é [key]" {
		t.Errorf("at the limit: %q", text)
	}
	if text := control.textToKeep("é "+key, most-1); text != "" {
		t.Errorf("past the limit: %q", text)
	}
}
