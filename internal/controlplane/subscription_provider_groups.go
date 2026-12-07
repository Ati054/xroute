package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"unicode"
)

func subscriptionProviderGroupMode(value any) string {
	switch subscriptionText(value) {
	case "select", "selector":
		return "selector"
	case "url-test", "urltest":
		return "urltest"
	default:
		return ""
	}
}

// Match only leaves from the same structured document. An unknown, ambiguous
// or nested member invalidates that group; it must not widen to the whole feed.
func attachSubscriptionProviderGroups(ctx context.Context, profile map[string]any, nodes []map[string]any, inline map[string][]map[string]any, nameCounts map[string]int, budget *int) error {
	var definitions []map[string]any
	for _, field := range []string{"proxy-groups", "outbounds"} {
		for _, group := range objects(profile[field]) {
			if group["protocol"] == nil && subscriptionProviderGroupMode(group["type"]) != "" {
				definitions = append(definitions, group)
			}
		}
	}
	if len(definitions) == 0 {
		return nil
	}
	if len(definitions) > 256 {
		return subscriptionResourceError()
	}
	nameOf := func(group map[string]any) string { return subscriptionStructuredField(group, "name", "tag") }
	groupNames := make(map[string]int)
	for _, group := range definitions {
		name := nameOf(group)
		groupNames[name]++
		nameCounts[name]++
	}
	byName := make(map[string]map[string]any, len(nodes))
	for _, node := range nodes {
		name := subscriptionText(node["label"])
		if _, duplicate := byName[name]; duplicate {
			byName[name] = nil
		} else {
			byName[name] = node
		}
	}
	providers := subscriptionObject(profile["proxy-providers"])
	for _, group := range definitions {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, mode := nameOf(group), subscriptionProviderGroupMode(group["type"])
		_, nameTaken := byName[name]
		if name == "" || len(name) > 128 || strings.ContainsFunc(name, unicode.IsControl) || groupNames[name] != 1 || nameTaken || unsupportedProviderGroupOptions(group) {
			continue
		}
		members, err := resolveProviderGroupMembers(group, byName, groupNames, providers, inline, budget)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			continue
		}
		preferred := subscriptionStructuredField(group, "default", "default-selected")
		preferredCount := 0
		for _, node := range members {
			if node["label"] == preferred {
				preferredCount++
			}
		}
		for i, node := range members {
			metadata := map[string]any{"name": name, "mode": mode}
			// The catalog has its own order. Keep the provider's first member
			// as the default in the absence of an unambiguous explicit choice.
			if mode == "selector" && ((preferredCount == 1 && node["label"] == preferred) || (preferredCount != 1 && i == 0)) {
				metadata["preferred"] = true
			}
			groups, _ := node["_provider_groups"].([]any)
			if len(groups) >= 32 {
				return subscriptionResourceError()
			}
			node["_provider_groups"] = append(groups, metadata)
		}
	}
	return nil
}

// Skip groups that would change membership or transport if these options
// were ignored. Provider health-check settings are replaced by route checks.
func unsupportedProviderGroupOptions(group map[string]any) bool {
	for _, field := range []string{"disable-udp", "interrupt_exist_connections"} {
		if value := group[field]; value != nil && value != false {
			return true
		}
	}
	for _, field := range []string{"interface-name", "dialer-proxy", "detour", "empty-fallback"} {
		if value := group[field]; value != nil && value != "" {
			return true
		}
	}
	if mark := group["routing-mark"]; mark != nil {
		if text, ok := mark.(string); ok {
			return text != "" && text != "0"
		}
		number, ok := numberToInt64(mark)
		return !ok || number != 0
	}
	return false
}

func resolveProviderGroupMembers(group map[string]any, byName map[string]map[string]any, groupNames map[string]int, providers map[string]any, inline map[string][]map[string]any, budget *int) ([]map[string]any, error) {
	raw := group["proxies"]
	if group["outbounds"] != nil {
		if raw != nil || group["use"] != nil {
			return nil, nil
		}
		raw = group["outbounds"]
	}
	references, validReferences := raw.([]any)
	sources, validSources := group["use"].([]any)
	if (raw != nil && !validReferences) || (group["use"] != nil && !validSources) {
		return nil, nil
	}
	for _, field := range []string{"include-all", "include-all-proxies", "include-all-providers"} {
		if value := group[field]; value != nil {
			if _, ok := value.(bool); !ok {
				return nil, nil
			}
		}
	}
	filter, valid := compileProviderGroupFilter(group)
	if !valid {
		return nil, nil
	}
	includeAll := group["include-all"] == true
	includeProxies := includeAll || group["include-all-proxies"] == true
	includeProviders := includeAll || group["include-all-providers"] == true
	if includeProviders {
		sources = make([]any, 0, len(providers))
		for _, name := range slices.Sorted(maps.Keys(providers)) {
			sources = append(sources, name)
		}
	}
	if len(references)+len(sources) > *budget {
		return nil, subscriptionResourceError()
	}
	*budget -= len(references) + len(sources)

	var members []map[string]any
	seen := make(map[string]bool)
	for _, raw := range references {
		name, ok := raw.(string)
		name = strings.TrimSpace(name)
		if !ok || byName[name] == nil || groupNames[name] != 0 {
			return nil, nil
		}
		if !seen[name] {
			seen[name] = true
			if node := byName[name]; !filter.excludes(node) {
				members = append(members, node)
			}
		}
	}
	if includeProxies {
		if len(byName) > *budget {
			return nil, subscriptionResourceError()
		}
		*budget -= len(byName)
		for _, name := range slices.Sorted(maps.Keys(byName)) {
			if seen[name] || !filter.includes(name) {
				continue
			}
			node := byName[name]
			if node == nil || groupNames[name] != 0 {
				return nil, nil
			}
			if !filter.excludes(node) {
				members = append(members, node)
			}
		}
	}
	clear(seen)
	for _, raw := range sources {
		name, ok := raw.(string)
		nodes := inline[name]
		if !ok || len(nodes) == 0 {
			return nil, nil
		}
		if seen[name] {
			continue
		}
		if len(nodes) > *budget {
			return nil, subscriptionResourceError()
		}
		*budget -= len(nodes)
		seen[name] = true
		for _, node := range nodes {
			if filter.includes(subscriptionText(node["label"])) && !filter.excludes(node) {
				members = append(members, node)
			}
		}
	}
	return members, nil
}

// Keep the group ID stable across reordering the profiles in a subscription.
// A name used by multiple profiles has no unambiguous membership.
func discardAmbiguousProviderGroups(node map[string]any, nameCounts map[string]int) {
	raw, _ := node["_provider_groups"].([]any)
	if len(raw) == 0 {
		return
	}
	unique := raw[:0]
	for _, value := range raw {
		if nameCounts[subscriptionText(subscriptionObject(value)["name"])] == 1 {
			unique = append(unique, value)
		}
	}
	if len(unique) == 0 {
		delete(node, "_provider_groups")
	} else {
		node["_provider_groups"] = unique
	}
}

func subscriptionProviderGroupMetadata(subscriptionID string, groups any) []any {
	var result []any
	for _, group := range objects(groups) {
		name, mode := subscriptionText(group["name"]), subscriptionText(group["mode"])
		if name == "" || mode != "selector" && mode != "urltest" {
			continue
		}
		sum := sha256.Sum256([]byte(subscriptionID + "\x00" + mode + "\x00" + name))
		metadata := map[string]any{"id": hex.EncodeToString(sum[:12]), "name": name, "mode": mode}
		if group["preferred"] == true {
			metadata["preferred"] = true
		}
		result = append(result, metadata)
	}
	return result
}
