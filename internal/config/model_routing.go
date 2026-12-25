package config

import (
	"math"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// maxResetSoonHours is a week, the longest window a provider reports.
const maxResetSoonHours = 7 * 24

// QuotaThresholds returns the low and recovery lines in percent remaining, for a
// login without a free reset. One that has a free reset keeps nothing back.
func (c ModelRoutingConfig) QuotaThresholds() (low, recoverAbove float64) {
	low, recoverAbove = 10, 15
	if c.LowQuotaPercent != nil {
		low = *c.LowQuotaPercent
	}
	if c.RecoverQuotaPercent != nil {
		recoverAbove = *c.RecoverQuotaPercent
	}
	return low, recoverAbove
}

// ResetSoon returns how long before its reset a window's reserve is lifted.
func (c ModelRoutingConfig) ResetSoon() time.Duration {
	hours := 5.0
	if c.ResetSoonHours != nil {
		hours = *c.ResetSoonHours
	}
	return time.Duration(hours * float64(time.Hour))
}

// Normalize applies the same routing rules to file and SDK configurations.
func (c *ModelRoutingConfig) Normalize() {
	c.LowQuotaPercent = clampSetting(c.LowQuotaPercent, 100)
	c.RecoverQuotaPercent = clampSetting(c.RecoverQuotaPercent, 100)
	c.ResetSoonHours = clampSetting(c.ResetSoonHours, maxResetSoonHours)
	low, recoverAbove := c.QuotaThresholds()
	if recoverAbove < low {
		log.Warn("model-routing: raising recover-quota-percent to low-quota-percent")
		c.RecoverQuotaPercent = &low
	}

	seen := make(map[string]bool, len(c.Routes))
	var routes []ModelRoute
	for _, route := range c.Routes {
		source := normalizeModelRouteTarget(ModelRouteTarget{Model: route.Model, Providers: route.Providers})
		key := strings.ToLower(source.Model)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		clean := ModelRoute{Model: source.Model, Providers: source.Providers}
		for _, fallback := range route.Fallbacks {
			if target := normalizeModelRouteTarget(fallback); target.Model != "" {
				clean.Fallbacks = append(clean.Fallbacks, target)
			}
		}
		for _, name := range route.ExceptKeys {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(clean.ExceptKeys, name) {
				clean.ExceptKeys = append(clean.ExceptKeys, name)
			}
		}
		routes = append(routes, clean)
	}
	c.Routes = routes
}

func clampSetting(value *float64, limit float64) *float64 {
	if value == nil || math.IsNaN(*value) {
		return nil
	}
	return new(min(limit, max(0, *value)))
}

func normalizeModelRouteTarget(target ModelRouteTarget) ModelRouteTarget {
	model := strings.TrimSpace(target.Model)
	if model == "" {
		return ModelRouteTarget{}
	}
	lower := strings.ToLower(model)
	if strings.HasPrefix(lower, "grok") || strings.HasPrefix(lower[strings.LastIndexByte(lower, '/')+1:], "grok") {
		log.Warn("model-routing: ignoring excluded Grok model")
		return ModelRouteTarget{}
	}
	var providers []string
	for _, provider := range target.Providers {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if provider == "xai" {
			log.Warn("model-routing: ignoring excluded xai provider")
			continue
		}
		if provider != "" && !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	// Removing a disallowed provider must not turn an explicit allowlist into discovery.
	if len(target.Providers) > 0 && len(providers) == 0 {
		return ModelRouteTarget{}
	}
	return ModelRouteTarget{Model: model, Providers: providers}
}
