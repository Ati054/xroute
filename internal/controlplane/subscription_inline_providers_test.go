package controlplane

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"
)

func TestInlineSubscriptionProviders(t *testing.T) {
	const yamlBody = `proxy-providers:
  z-last:
    type: inline
    payload:
      - {name: Last, type: http, server: http.example.test, port: 8080}
  remote:
    type: http
    url: https://unreachable.example.test/subscription
  disk:
    type: file
    path: never-read.yaml
  a-first:
    type: inline
    payload:
      - {name: First, type: socks5, server: socks.example.test, port: 1080}
      - {name: Via bridge, type: socks5, server: peer.example.test, port: 1080, dialer-proxy: First}
  shared-dialer:
    type: inline
    dialer-proxy: First
    payload:
      - {name: Via provider dialer, type: socks5, server: downstream.example.test, port: 1080}
`
	const plainJSON = `{"proxies":[{"name":"Top","type":"http","server":"top.example.test","port":8080}],"proxy-providers":{"embedded":{"type":"inline","payload":[{"name":"First","type":"socks5","server":"socks.example.test","port":1080}]}}}`
	for _, test := range []struct {
		name, body string
		labels     []string
		skipped    int
	}{
		{"yaml", yamlBody, []string{"First", "Last"}, 2},
		{"base64", base64.StdEncoding.EncodeToString([]byte(yamlBody)), []string{"First", "Last"}, 2},
		{"json", plainJSON, []string{"Top", "First"}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var names []string
			stats, err := walkProxySubscription(context.Background(), []byte(test.body), subscriptionWalkOptions{}, func(node map[string]any) error {
				names = append(names, subscriptionText(node["label"]))
				return nil
			})
			if err != nil || !slices.Equal(names, test.labels) || stats.SkippedNodes != test.skipped {
				t.Fatalf("nodes=%v skipped=%d err=%v", names, stats.SkippedNodes, err)
			}
		})
	}
	for _, test := range []struct {
		name, provider string
		limit          int
		code           string
	}{
		{"quota across lists", `{"type":"inline","payload":[{"name":"First","type":"socks5","server":"socks.example.test","port":1080}]}`, 1, "too_many_nodes"},
		{"malformed payload", `{"type":"inline","payload":{}}`, 0, "invalid_content"},
		{"unknown override", `{"type":"inline","payload":[],"override":{"interface-name":"eth0"}}`, 0, "invalid_content"},
		{"unrepresented interface", `{"type":"inline","payload":[{"name":"First","type":"socks5","server":"socks.example.test","port":1080,"interface-name":"eth0"}]}`, 0, "invalid_content"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"proxies":[{"name":"Top","type":"http","server":"top.example.test","port":8080}],"proxy-providers":{"embedded":` + test.provider + `}}`
			calls := 0
			_, err := walkProxySubscription(context.Background(), []byte(body), subscriptionWalkOptions{MaxNodes: test.limit}, func(map[string]any) error { calls++; return nil })
			if err == nil || subscriptionRefreshErrorCode(err) != test.code || calls != 0 {
				t.Fatalf("emitted=%d err=%v", calls, err)
			}
		})
	}
}
