package service

import (
	"slices"
	"strings"
)

func expandAnthropicLongContextModels(group *Group, models []string, accounts []Account, onSupported func(id, base string, account *Account)) []string {
	result := cloneStringSlice(models)
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		seen[strings.ToLower(model)] = true
	}
	for _, model := range models {
		if strings.HasSuffix(strings.ToLower(model), claudeCodeLongContextModelSuffix) || strings.Contains(model, "*") {
			continue
		}
		var routedAccountIDs []int64
		if group != nil {
			routedAccountIDs = group.GetRoutingAccountIDs(model)
		}
		variant := model + claudeCodeLongContextModelSuffix
		variantKey := strings.ToLower(variant)
		if seen[variantKey] {
			continue
		}
		for i := range accounts {
			account := &accounts[i]
			if !account.IsAnthropic() || !account.IsModelSupported(model) ||
				(len(routedAccountIDs) > 0 && !slices.Contains(routedAccountIDs, account.ID)) {
				continue
			}
			metadata, ok := account.GetUpstreamModelMetadata(account.GetMappedModel(model))
			if !ok || metadata.ContextWindow < 900_000 {
				continue
			}
			if !seen[variantKey] {
				result = append(result, variant)
				seen[variantKey] = true
			}
			onSupported(variant, model, account)
		}
	}
	return result
}
