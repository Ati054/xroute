package controlplane

import (
	"context"
	"maps"
	"slices"
)

// Reuse the same node quotas and checks as the top-level list. The only
// provider data read here is the decoded document, never a URL or file path.
func walkInlineSubscriptionProviders(ctx context.Context, raw any, add func(string, map[string]any) error) error {
	providers := subscriptionObject(raw)
	if raw != nil && providers == nil {
		return subscriptionContentError()
	}
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		provider := subscriptionObject(providers[name])
		if provider["type"] != "inline" {
			continue
		}
		for field := range provider {
			switch field {
			case "type", "payload", "override", "health-check", "dialer-proxy":
			default:
				return subscriptionContentError()
			}
		}
		payload, ok := provider["payload"].([]any)
		if !ok {
			return subscriptionContentError()
		}
		overrides := subscriptionObject(provider["override"])
		if provider["override"] != nil && overrides == nil {
			return subscriptionContentError()
		}
		for field, value := range overrides {
			switch field {
			case "dialer-proxy":
				_, ok = value.(string)
			case "udp":
				_, ok = value.(bool)
			default:
				ok = false
			}
			if !ok {
				return subscriptionContentError()
			}
		}
		var dialer string
		if rawDialer := provider["dialer-proxy"]; rawDialer != nil {
			dialer, ok = rawDialer.(string)
			if !ok {
				return subscriptionContentError()
			}
		}
		for _, item := range payload {
			if err := ctx.Err(); err != nil {
				return err
			}
			node := subscriptionObject(item)
			if len(node) == 0 || subscriptionText(node["type"]) == "" || subscriptionText(node["name"]) == "" || node["protocol"] != nil {
				return subscriptionContentError()
			}
			for _, field := range []string{"interface-name", "routing-mark", "udp-over-tcp"} {
				if _, present := node[field]; present {
					return subscriptionContentError()
				}
			}
			if len(overrides) != 0 || dialer != "" {
				node = maps.Clone(node)
				maps.Copy(node, overrides)
				if dialer != "" {
					// Keep the dependency visible to the normal node converter.
					// It skips dependent nodes and their groups without losing
					// independent nodes from the same document.
					node["dialer-proxy"] = dialer
				}
			}
			if err := add(name, node); err != nil {
				return err
			}
		}
	}
	return nil
}
