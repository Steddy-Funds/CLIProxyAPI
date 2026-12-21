package config

import (
	"math"
	"slices"
	"strings"

	log "github.com/sirupsen/logrus"
)

// QuotaThresholds returns the low and recovery lines in percent remaining.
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

// Normalize applies the same routing rules to file and SDK configurations.
func (c *ModelRoutingConfig) Normalize() {
	c.LowQuotaPercent = normalizeQuotaPercent(c.LowQuotaPercent)
	c.RecoverQuotaPercent = normalizeQuotaPercent(c.RecoverQuotaPercent)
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
		routes = append(routes, clean)
	}
	c.Routes = routes
}

func normalizeQuotaPercent(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) {
		return nil
	}
	return new(min(100, max(0, *value)))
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
