package controlplane

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestSubscriptionSimpleOutlineAccessKey(t *testing.T) {
	const profile = `{"server":"edge.example.test","server_port":8388,"password":"test-account","method":"chacha20-ietf-poly1305"}`
	for _, body := range []string{profile, base64.StdEncoding.EncodeToString([]byte(profile))} {
		stats, err := walkProxySubscription(context.Background(), []byte(body), subscriptionWalkOptions{}, func(node map[string]any) error {
			var outbound struct {
				Protocol string
				Settings struct {
					Address, Method, Password string
					Port                      int
				}
			}
			if err := json.Unmarshal([]byte(subscriptionText(node["_native_xray"])), &outbound); err != nil {
				return err
			}
			if outbound.Protocol != "shadowsocks" || outbound.Settings.Address != "edge.example.test" ||
				outbound.Settings.Port != 8388 || outbound.Settings.Method != "chacha20-ietf-poly1305" ||
				outbound.Settings.Password != "test-account" {
				t.Fatal("Outline connection parameters changed during import")
			}
			return nil
		})
		if err != nil || stats.EmittedNodes != 1 {
			t.Fatalf("simple Outline import: %+v %v", stats, err)
		}
	}
	for _, extra := range []string{`"prefix":"GET "`, `"plugin":"example"`, `"transport":{"$type":"shadowsocks"}`} {
		body := strings.TrimSuffix(profile, "}") + "," + extra + "}"
		_, err := walkProxySubscription(context.Background(), []byte(body), subscriptionWalkOptions{}, func(map[string]any) error {
			t.Fatal("imported an incomplete Outline configuration")
			return nil
		})
		if subscriptionRefreshErrorCode(err) != "unsupported_nodes" {
			t.Fatalf("unexpected result for extended Outline configuration: %v", err)
		}
	}
}
