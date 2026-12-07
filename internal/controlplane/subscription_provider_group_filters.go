package controlplane

import (
	"regexp"
	"strings"
)

type providerGroupFilter struct {
	include, exclude []*regexp.Regexp
	excludeTypes     []string
}

func compileProviderGroupFilter(group map[string]any) (providerGroupFilter, bool) {
	var filter providerGroupFilter
	for _, field := range []struct {
		key    string
		target *[]*regexp.Regexp
	}{{"filter", &filter.include}, {"exclude-filter", &filter.exclude}} {
		if group[field.key] == nil || group[field.key] == "" {
			continue
		}
		text, ok := group[field.key].(string)
		if !ok || len(text) > 1024 || strings.Count(text, "`") >= 16 {
			return providerGroupFilter{}, false
		}
		for _, pattern := range strings.Split(text, "`") {
			predicate, err := regexp.Compile(pattern)
			if err != nil {
				return providerGroupFilter{}, false
			}
			*field.target = append(*field.target, predicate)
		}
	}
	if raw := group["exclude-type"]; raw != nil {
		text, ok := raw.(string)
		if !ok || len(text) > 256 {
			return providerGroupFilter{}, false
		}
		if text != "" {
			filter.excludeTypes = strings.Split(text, "|")
		}
	}
	return filter, true
}

func (filter providerGroupFilter) includes(name string) bool {
	if len(filter.include) == 0 {
		return true
	}
	for _, pattern := range filter.include {
		if pattern.MatchString(name) {
			return true
		}
	}
	return false
}

func (filter providerGroupFilter) excludes(node map[string]any) bool {
	name := subscriptionText(node["label"])
	for _, pattern := range filter.exclude {
		if pattern.MatchString(name) {
			return true
		}
	}
	protocol := subscriptionNodeProtocol(node)
	if protocol == "reality" {
		protocol = "vless"
	}
	for _, kind := range filter.excludeTypes {
		if strings.EqualFold(kind, "Socks5") {
			kind = "socks"
		}
		if strings.EqualFold(kind, protocol) {
			return true
		}
	}
	return false
}
