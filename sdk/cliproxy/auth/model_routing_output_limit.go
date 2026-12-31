package auth

import (
	"cmp"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

var outputLimitPaths = [...]string{
	"max_tokens",
	"max_completion_tokens",
	"max_output_tokens",
	"maxOutputTokens",
	"generationConfig.maxOutputTokens",
	"generationConfig.max_output_tokens",
	"generation_config.maxOutputTokens",
	"generation_config.max_output_tokens",
}

func (step modelRouteStep) outputLimit() int64 {
	info := registry.GetGlobalRegistry().GetModelInfo(canonicalModelKey(step.model), step.provider)
	if info == nil {
		return 0
	}
	limit := cmp.Or(info.MaxCompletionTokens, info.OutputTokenLimit)
	if limit == 0 && info.MetadataModelID != "" {
		if native := registry.LookupStaticModelInfoByChannel(info.MetadataModelID, step.provider); native != nil {
			limit = cmp.Or(native.MaxCompletionTokens, native.OutputTokenLimit)
		}
	}
	return int64(limit)
}

func capOutputLimit(payload []byte, limit int64) []byte {
	if limit <= 0 {
		return payload
	}
	for _, path := range outputLimitPaths {
		if ojson.GetBytesNoCopy(payload, path).Int() <= limit {
			continue
		}
		if capped, err := ojson.SetBytes(payload, path, limit); err == nil {
			payload = capped
		}
	}
	return payload
}
