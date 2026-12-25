package keybudget

import (
	"crypto/sha256"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type clientKeys struct {
	hashes  map[[sha256.Size]byte]struct{}
	lengths []int
}

func hashedClientKeys(keys []string) *clientKeys {
	hashed := &clientKeys{hashes: make(map[[sha256.Size]byte]struct{}, len(keys))}
	for _, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			hashed.hashes[sha256.Sum256([]byte(key))] = struct{}{}
			hashed.lengths = append(hashed.lengths, len(key))
		}
	}
	slices.Sort(hashed.lengths)
	hashed.lengths = slices.Compact(hashed.lengths)
	return hashed
}

func (k *clientKeys) hideIn(text string) string {
	text = util.HideChildKeys(text)
	if k == nil {
		return text
	}
	raw := []byte(text)
	ofAKey := make([]bool, len(raw))
	found := false
	for _, length := range k.lengths {
		for start := 0; start+length <= len(raw); start++ {
			if _, isKey := k.hashes[sha256.Sum256(raw[start:start+length])]; isKey {
				found = true
				for i := range length {
					ofAKey[start+i] = true
				}
			}
		}
	}
	if !found {
		return text
	}
	var shown strings.Builder
	for i, char := range raw {
		switch {
		case !ofAKey[i]:
			shown.WriteByte(char)
		case i == 0 || !ofAKey[i-1]:
			shown.WriteString(hiddenKey)
		}
	}
	return shown.String()
}
