package keybudget

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

const (
	namesVersion  = 1
	maxNamesBytes = 1 << 20
)

type keyNames struct {
	byHash map[[sha256.Size]byte]string
	size   int64
	mod    time.Time
}

func (n *keyNames) Of(principal string) string {
	if n != nil {
		if name, ok := n.byHash[sha256.Sum256([]byte(principal))]; ok {
			return name
		}
	}
	return OtherKey
}

func (n *keyNames) current(path string) bool {
	if n == nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && n.size == info.Size() && n.mod.Equal(info.ModTime())
}

func readNames(path string) (*keyNames, *Problem) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &Problem{Code: ProblemNamesMissing, Message: "the file with the key names is missing"}
	}
	if err != nil || info.Size() > maxNamesBytes {
		return nil, &Problem{Code: ProblemNamesUnreadable, Message: "the file with the key names can't be read"}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, &Problem{Code: ProblemNamesUnreadable, Message: "the file with the key names can't be read"}
	}
	var file struct {
		Version int               `json:"version"`
		Names   map[string]string `json:"names"`
	}
	if json.Unmarshal(content, &file) != nil || file.Version != namesVersion {
		return nil, &Problem{Code: ProblemNamesUnreadable, Message: "the file with the key names isn't valid"}
	}
	names := &keyNames{byHash: make(map[[sha256.Size]byte]string, len(file.Names)), size: info.Size(), mod: info.ModTime()}
	for hash, name := range file.Names {
		decoded, errHex := hex.DecodeString(strings.TrimSpace(hash))
		if name = strings.TrimSpace(name); errHex != nil || len(decoded) != sha256.Size || name == "" {
			return nil, &Problem{Code: ProblemNamesUnreadable, Message: "the file with the key names has an entry that isn't valid"}
		}
		names.byHash[[sha256.Size]byte(decoded)] = name
	}
	return names, nil
}

const (
	claudeAgentHeader       = "X-Claude-Code-Agent-Id"
	codexTurnMetadataHeader = "X-Codex-Turn-Metadata"
	codexSubagentHeader     = "X-Openai-Subagent"

	codexSpawnedKind     = "thread_spawn"
	codexSpawnedSubagent = "collab_spawn"
)

func isSubagent(header http.Header, frame []byte) bool {
	if agent := strings.TrimSpace(header.Get(claudeAgentHeader)); agent != "" && agent != "main" {
		return true
	}
	if spawnedByCodex(header.Get(codexTurnMetadataHeader), header.Get(codexSubagentHeader)) {
		return true
	}
	if len(frame) == 0 {
		return false
	}
	metadata := ojson.GetBytesNoCopy(frame, "client_metadata")
	return spawnedByCodex(
		metadata.Get(strings.ToLower(codexTurnMetadataHeader)).String(),
		metadata.Get(strings.ToLower(codexSubagentHeader)).String(),
	)
}

func spawnedByCodex(turnMetadata, subagent string) bool {
	if turnMetadata != "" {
		if kind := ojson.Get(turnMetadata, "subagent_kind").String(); kind != "" {
			return kind == codexSpawnedKind
		}
	}
	return strings.TrimSpace(subagent) == codexSpawnedSubagent
}
