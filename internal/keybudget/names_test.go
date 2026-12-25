package keybudget

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func writeNames(t testing.TB, path string, names map[string]string) {
	t.Helper()
	hashed := map[string]string{}
	for key, name := range names {
		hashed[hashOf(key)] = name
	}
	content, err := json.Marshal(map[string]any{"version": 1, "names": hashed})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".new", content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestSubagentMarksSeenOnClaudeCode2_1_354AndCodex0_179(t *testing.T) {
	for name, test := range map[string]struct {
		header map[string]string
		frame  string
		want   bool
	}{
		"claude main agent":            {header: map[string]string{"X-Claude-Code-Session-Id": "s"}},
		"claude main agent named":      {header: map[string]string{"X-Claude-Code-Agent-Id": "main"}},
		"claude sub-agent":             {header: map[string]string{"X-Claude-Code-Agent-Id": "a1b2"}, want: true},
		"codex main agent":             {header: map[string]string{"X-Codex-Turn-Metadata": `{"turn_id":"t"}`}},
		"codex compacting":             {header: map[string]string{"X-Codex-Turn-Metadata": `{"turn_id":"t"}`, "X-Openai-Subagent": "compact"}},
		"codex review":                 {header: map[string]string{"X-Openai-Subagent": "review"}},
		"codex spawned":                {header: map[string]string{"X-Codex-Turn-Metadata": `{"subagent_kind":"thread_spawn"}`}, want: true},
		"codex spawned, header alone":  {header: map[string]string{"X-Openai-Subagent": "collab_spawn"}, want: true},
		"metadata wins over header":    {header: map[string]string{"X-Codex-Turn-Metadata": `{"subagent_kind":"compact"}`, "X-Openai-Subagent": "collab_spawn"}},
		"codex frame spawned":          {frame: `{"client_metadata":{"x-codex-turn-metadata":"{\"subagent_kind\":\"thread_spawn\"}"}}`, want: true},
		"codex frame of a main agent":  {frame: `{"client_metadata":{"x-codex-turn-metadata":"{\"turn_id\":\"t\"}"}}`},
		"codex frame that is no JSON":  {frame: `{"client_metadata":[[[`},
		"codex header that is no JSON": {header: map[string]string{"X-Codex-Turn-Metadata": `{"subagent_kind":`}},
	} {
		header := http.Header{}
		for key, value := range test.header {
			header.Set(key, value)
		}
		if got := isSubagent(header, []byte(test.frame)); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestNamesFileProblemsShowNeitherPathNorContent(t *testing.T) {
	const marker = "marker-7f3a"
	path := filepath.Join(t.TempDir(), marker)
	for content, code := range map[string]string{
		"":              ProblemNamesMissing,
		"{" + marker:    ProblemNamesUnreadable,
		`{"version":2}`: ProblemNamesUnreadable,
		`{"version":1,"names":{"` + marker + `":"a"}}`:         ProblemNamesUnreadable,
		`{"version":1,"names":{"` + hashOf(marker) + `":" "}}`: ProblemNamesUnreadable,
	} {
		if content != "" {
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		names, problem := readNames(path)
		if names != nil || problem == nil || problem.Code != code || strings.Contains(problem.Message, marker) {
			t.Errorf("%q: %v %+v", content, names, problem)
		}
		_ = os.Remove(path)
	}
}
