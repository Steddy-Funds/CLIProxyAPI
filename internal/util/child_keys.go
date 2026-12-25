package util

import (
	"strings"

	"github.com/MoeForge/moego/regexp"
)

const (
	ChildKeyPrefix = "sk-t3c-"

	hiddenChildKey = "[key]"
)

var childKey = regexp.MustCompile(ChildKeyPrefix + `[0-9A-Za-z._-]+`)

func HideChildKeys(text string) string {
	if !strings.Contains(text, ChildKeyPrefix) {
		return text
	}
	return childKey.ReplaceAllString(text, hiddenChildKey)
}
