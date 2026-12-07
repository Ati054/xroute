package controlplane

import (
	"context"
	"maps"
	"net/http"
	"testing"
)

func TestImportedSelectorKeepsProviderDefaultAcrossCatalogOrder(t *testing.T) {
	const profile = `proxies:
  - {name: Berlin, type: http, server: ber.example.test, port: 8080}
  - {name: Paris, type: http, server: par.example.test, port: 8080}
proxy-groups:
  - {name: Forward, type: select, proxies: [Berlin, Paris]}
  - {name: Reversed, type: select, proxies: [Paris, Berlin]}
  - {name: Explicit, type: select, proxies: [Berlin, Paris], default-selected: Paris}
  - {name: Missing, type: select, proxies: [Paris, Berlin], default-selected: Unknown}
  - {name: Auto, type: url-test, proxies: [Berlin, Paris]}
`
	chosen := make(map[string]string)
	_, err := walkProxySubscription(context.Background(), []byte(profile), subscriptionWalkOptions{}, func(node map[string]any) error {
		for _, group := range objects(node["_provider_groups"]) {
			if group["preferred"] == true {
				name := subscriptionText(group["name"])
				if _, duplicate := chosen[name]; duplicate {
					t.Errorf("multiple defaults in %s", name)
				}
				chosen[name] = subscriptionText(node["label"])
			}
		}
		return nil
	})
	want := map[string]string{"Forward": "Berlin", "Reversed": "Paris", "Explicit": "Paris", "Missing": "Paris"}
	if err != nil || !maps.Equal(chosen, want) {
		t.Fatalf("preferred members: %v, error: %v", chosen, err)
	}
}

func TestImportedSubscriptionGroupsPublishedWithCatalog(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "group-source")
	const yamlBody = `proxies:
  - {name: Berlin, type: http, server: de.example.test, port: 8080}
  - {name: Amsterdam, type: socks5, server: nl.example.test, port: 1080}
proxy-groups:
  - {name: Manual, type: select, proxies: [Berlin, Amsterdam], default: Amsterdam}
  - {name: Auto, type: url-test, proxies: [Amsterdam]}
  - {name: Nested, type: select, proxies: [Auto, Berlin]}
  - {name: Unresolved, type: url-test, proxies: [Berlin, DIRECT]}
  - {name: Ambiguous, type: select, proxies: [Berlin]}
  - {name: Ambiguous, type: url-test, proxies: [Amsterdam]}
`
	catalogIntegrationRefresh(t, server, cookie, csrf, "group-source", []byte(yamlBody), 1893456000)
	response := performRequest(t, server, http.MethodGet, apiPrefix+"/subscriptions/group-source/nodes", nil, nil, cookie)
	if response.Code != http.StatusOK {
		t.Fatalf("group metadata status: %d", response.Code)
	}
	members := map[string][]map[string]any{}
	for _, node := range objects(decodeResponse(t, response)["nodes"]) {
		members[subscriptionText(node["label"])] = objects(node["provider_groups"])
	}
	berlin, amsterdam := members["Berlin"], members["Amsterdam"]
	if len(berlin) != 1 || len(amsterdam) != 2 || berlin[0]["mode"] != "selector" || berlin[0]["id"] != amsterdam[0]["id"] ||
		amsterdam[0]["preferred"] != true || amsterdam[1]["mode"] != "urltest" || amsterdam[1]["id"] == berlin[0]["id"] {
		t.Fatalf("unexpected provider group membership: %#v", members)
	}
}

func TestImportedSubscriptionGroupsDoNotMergeAcrossProfiles(t *testing.T) {
	const profiles = `[
  {"outbounds":[
    {"type":"socks","tag":"first","server":"one.example.test","server_port":1080},
    {"type":"urltest","tag":"Shared","outbounds":["first"]},
    {"type":"selector","tag":"Unique","outbounds":["first"]}]},
  {"outbounds":[
    {"type":"socks","tag":"second","server":"two.example.test","server_port":1080},
    {"type":"urltest","tag":"Shared","outbounds":["second"]}]}
]`
	members := make(map[string][]map[string]any)
	_, err := walkProxySubscription(context.Background(), []byte(profiles), subscriptionWalkOptions{}, func(node map[string]any) error {
		members[subscriptionText(node["label"])] = objects(node["_provider_groups"])
		return nil
	})
	first, second := members["first"], members["second"]
	if err != nil || len(members) != 2 || len(first) != 1 || first[0]["name"] != "Unique" || len(second) != 0 {
		t.Fatalf("ambiguous groups crossed profiles: %#v (%v)", members, err)
	}
}

func TestImportedSubscriptionGroupsResolveOnlyCompleteInlineProviders(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "provider-groups")
	const body = `proxies:
  - {name: Berlin, type: http, server: direct.example.test, port: 8080}
proxy-providers:
  local:
    type: inline
    payload:
      - {name: Amsterdam, type: socks5, server: ams.example.test, port: 1080}
  unrelated:
    type: inline
    payload:
      - {name: Helsinki, type: socks5, server: hel.example.test, port: 1080}
  incomplete:
    type: inline
    payload:
      - {name: Paris, type: socks5, server: par.example.test, port: 1080}
      - {name: Unknown, type: unsupported}
  external: {type: http, url: https://example.test/never-fetch}
proxy-groups:
  - {name: Auto, type: url-test, use: [local, local], include-all: false}
  - {name: Manual, type: select, proxies: [Berlin], use: [local], default-selected: Amsterdam}
  - {name: External, type: select, proxies: [Berlin], use: [external]}
  - {name: Incomplete, type: select, use: [incomplete]}
  - {name: Filtered, type: url-test, use: [local], exclude-filter: Amsterdam}
  - {name: IncludeAll, type: url-test, proxies: [Berlin], include-all: true}
  - {name: UnknownProvider, type: select, proxies: [Berlin], use: [missing]}
  - {name: WrongScope, type: select, proxies: [Amsterdam]}
  - {name: NoUDP, type: url-test, proxies: [Berlin], disable-udp: true}
  - {name: Marked, type: url-test, proxies: [Berlin], routing-mark: 11451}
`
	catalogIntegrationRefresh(t, server, cookie, csrf, "provider-groups", []byte(body), 1893456000)
	response := performRequest(t, server, http.MethodGet, apiPrefix+"/subscriptions/provider-groups/nodes", nil, nil, cookie)
	if response.Code != http.StatusOK {
		t.Fatalf("group metadata status: %d", response.Code)
	}
	members := make(map[string][]map[string]any)
	for _, node := range objects(decodeResponse(t, response)["nodes"]) {
		members[subscriptionText(node["label"])] = objects(node["provider_groups"])
	}
	berlin, amsterdam := members["Berlin"], members["Amsterdam"]
	if len(members) != 4 || len(berlin) != 1 || berlin[0]["name"] != "Manual" ||
		len(amsterdam) != 2 || amsterdam[0]["name"] != "Auto" || amsterdam[1]["id"] != berlin[0]["id"] ||
		amsterdam[1]["preferred"] != true || len(members["Helsinki"]) != 0 || len(members["Paris"]) != 0 {
		t.Fatalf("unexpected inline group membership: %#v", members)
	}
}

func TestImportedSubscriptionGroupsApplyMihomoFilters(t *testing.T) {
	const profile = `proxies:
  - {name: Berlin, type: http, server: ber.example.test, port: 8080}
  - {name: Paris, type: socks5, server: par.example.test, port: 1080}
  - {name: Helsinki Slow, type: socks5, server: hel.example.test, port: 1080}
proxy-providers:
  local:
    type: inline
    payload:
      - {name: Amsterdam, type: socks5, server: ams.example.test, port: 1080}
      - {name: Amsterdam Slow, type: socks5, server: ams2.example.test, port: 1080}
proxy-groups:
  - {name: All, type: url-test, include-all: true, filter: '^A|^H|^B', exclude-filter: Slow, exclude-type: Http}
  - {name: Manual, type: select, proxies: [Paris], include-all-proxies: true, filter: '^Berlin$'}
  - {name: Local, type: select, include-all-providers: true, exclude-filter: Slow, default-selected: Amsterdam}
  - {name: WithoutSocks, type: select, include-all: true, exclude-type: Socks5}
  - {name: Invalid, type: select, proxies: [Paris], filter: '(?=Paris)'}
`
	members := make(map[string]string)
	_, err := walkProxySubscription(context.Background(), []byte(profile), subscriptionWalkOptions{}, func(node map[string]any) error {
		for _, group := range objects(node["_provider_groups"]) {
			name := subscriptionText(group["name"])
			members[name] += subscriptionText(node["label"]) + ","
		}
		return nil
	})
	if err != nil || len(members) != 4 || members["All"] != "Amsterdam," ||
		members["Manual"] != "Berlin,Paris," || members["Local"] != "Amsterdam," || members["WithoutSocks"] != "Berlin," {
		t.Fatalf("unexpected filtered groups: %#v (%v)", members, err)
	}
}
