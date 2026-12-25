package gemini

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const (
	agyDefaultFamily      = "gemini-4-neon"
	agyDefaultGeminiLevel = "high"
	agyDefaultClaudeLevel = "medium"
)

type agyGroup int

const (
	agyDefaultGroup agyGroup = iota
	agyGeminiGroup
	agyOrchestratorGroup
	agyOtherGroup
)

type agyModel struct {
	info   *registry.ModelInfo
	family string
	level  string
	group  agyGroup
}

func isAgyGatewayClient(userAgent string) bool {
	return strings.HasPrefix(userAgent, "antigravity/cli/") && strings.Contains(userAgent, "auth_method=gateway")
}

func agyModelList(allModels []map[string]any, offered []*registry.ModelInfo) []map[string]any {
	byID := make(map[string]map[string]any, len(allModels))
	for _, model := range allModels {
		name, _ := model["name"].(string)
		byID[strings.TrimPrefix(name, "models/")] = model
	}
	listed := make([]map[string]any, 0, len(offered))
	for _, info := range agyModelInfos(offered) {
		model, ok := byID[info.ID]
		if !ok {
			continue
		}
		renamed := maps.Clone(model)
		renamed["displayName"] = info.DisplayName
		listed = append(listed, renamed)
	}
	if len(listed) == 0 {
		return allModels
	}
	return listed
}

func agyModelInfos(offered []*registry.ModelInfo) []*registry.ModelInfo {
	models := make([]agyModel, 0, len(offered))
	familyNames := make(map[string]string)
	for _, info := range offered {
		model, ok := agyModelOf(info)
		if !ok {
			continue
		}
		models = append(models, model)
		if name, hasLevel := cutAgyLevel(info.DisplayName, model.level); hasLevel {
			familyNames[model.family] = max(familyNames[model.family], name)
		}
	}
	slices.SortFunc(models, compareAgyModels)

	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		info := *model.info
		if name := familyNames[model.family]; name != "" {
			info.DisplayName = name + " (" + agyLevelName(model.level) + ")"
		}
		infos = append(infos, &info)
	}
	return infos
}

func agyModelOf(info *registry.ModelInfo) (agyModel, bool) {
	if info == nil || info.DisplayName == "" || strings.EqualFold(info.DisplayName, info.ID) {
		return agyModel{}, false
	}
	if slices.ContainsFunc(info.SupportedOutputModalities, isImageModality) {
		return agyModel{}, false
	}
	id := strings.ToLower(info.ID)
	if strings.Contains(id, "/") || strings.HasPrefix(id, "gpt-") || strings.Contains(id, "-image") {
		return agyModel{}, false
	}
	if strings.Contains(id, "-orchestrator") {
		return agyModel{info: info, family: id, group: agyOrchestratorGroup}, true
	}
	separator := strings.LastIndexByte(id, '-')
	if separator <= 0 {
		return agyModel{}, false
	}
	family, level := id[:separator], id[separator+1:]
	if level == "" || strings.HasSuffix(family, "-tiered") || antigravitycatalog.NormalizeThinkingLevelString(level) != level {
		return agyModel{}, false
	}
	return agyModel{info: info, family: family, level: level, group: agyGroupOf(family)}, true
}

func isImageModality(modality string) bool {
	return strings.EqualFold(modality, "image")
}

func agyGroupOf(family string) agyGroup {
	switch {
	case family == agyDefaultFamily:
		return agyDefaultGroup
	case strings.HasPrefix(family, "gemini-"):
		return agyGeminiGroup
	default:
		return agyOtherGroup
	}
}

func compareAgyModels(left, right agyModel) int {
	return cmp.Or(
		cmp.Compare(left.group, right.group),
		cmp.Compare(left.family, right.family),
		cmp.Compare(agyLevelRank(left), agyLevelRank(right)),
		cmp.Compare(left.info.ID, right.info.ID),
	)
}

func agyLevelRank(model agyModel) int {
	defaultLevel := agyDefaultGeminiLevel
	if strings.HasPrefix(model.family, "claude-") {
		defaultLevel = agyDefaultClaudeLevel
	}
	if model.level == defaultLevel {
		return -1
	}
	return slices.Index(antigravitycatalog.CanonicalThinkingLevelOrder(), model.level)
}

func cutAgyLevel(displayName, level string) (string, bool) {
	if level == "" {
		return "", false
	}
	suffix := " (" + level + ")"
	end := len(displayName) - len(suffix)
	if end <= 0 || !strings.EqualFold(displayName[end:], suffix) {
		return "", false
	}
	return displayName[:end], true
}

func agyLevelName(level string) string {
	if level == "xhigh" {
		return "XHigh"
	}
	return strings.ToUpper(level[:1]) + level[1:]
}
