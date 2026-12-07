package controlplane

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestXraySubscriptionTypedFieldNames(t *testing.T) {
	const profile = `{"REMARKS":"Example","OUTBOUNDS":[
		{"Protocol":"vless","Tag":"proxy","Settings":{"Vnext":[{"Address":"edge.example.test","Port":443,"Users":[{"Id":"test-account"}]}]},
		 "StreamSettings":{"Method":"tcp","Security":"reality","RealitySettings":{"PublicKey":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","ShortId":"01"}}},
		{"Protocol":"hysteria","Settings":{"Address":"other.example.test","Port":443,"Version":2},
		 "StreamSettings":{"Network":"hysteria","Security":"TLS","HysteriaSettings":{"Auth":"example-account"}}}
	]}`
	var nodes []map[string]any
	stats, err := walkProxySubscription(context.Background(), []byte(profile), subscriptionWalkOptions{}, func(node map[string]any) error {
		nodes = append(nodes, node)
		return nil
	})
	if err != nil || len(nodes) != 2 || stats.SkippedNodes != 0 {
		t.Fatalf("mixed-case profile: %+v %v", stats, err)
	}
	if subscriptionNodeProtocol(nodes[0]) != "reality" || nodes[0]["label"] != "Example" ||
		nodes[0]["_uuid"] != "test-account" || nodes[1]["_password"] != "example-account" {
		t.Fatal("catalog disagrees with Xray's case-insensitive field handling")
	}

	bad := strings.Replace(profile, `"ShortId":"01"`, `"ShortId":"not-hex"`, 1)
	stats, err = walkProxySubscription(context.Background(), []byte(bad), subscriptionWalkOptions{}, func(map[string]any) error { return nil })
	if err != nil || stats.InvalidXrayReality != 1 || stats.EmittedNodes != 1 {
		t.Fatalf("mixed-case REALITY validation: %+v %v", stats, err)
	}
	const headers = `{"protocol":"vless","settings":{"address":"edge.example.test","port":443,"id":"test-account"},
		"streamSettings":{"Network":"ws","wsSettings":{"headers":{"SECURITY":"example"}}}}`
	_, err = walkProxySubscription(context.Background(), []byte(headers), subscriptionWalkOptions{}, func(node map[string]any) error {
		if !strings.Contains(subscriptionText(node["_native_xray"]), `"SECURITY":"example"`) {
			t.Fatal("user-defined HTTP header was renamed")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestXraySubscriptionSplitDownload(t *testing.T) {
	const inner = `{"address":"EDGE.example.test","port":8443,"network":"splithttp"}`
	for _, tc := range []struct {
		name     string
		settings string
		accept   bool
	}{
		{"ordinary extra", `{"xhttpSettings":{"extra":{"noGRPCHeader":true}}}`, true},
		{"direct", `{"splithttpSettings":{"downloadSettings":` + inner + `}}`, true},
		{"extra replaces direct", `{"xhttpSettings":{"downloadSettings":{},"extra":{"DownloadSettings":` + inner + `}}}`, true},
		{"missing address", `{"xhttpSettings":{"downloadSettings":{"port":443,"network":"xhttp"}}}`, false},
		{"missing port", `{"xhttpSettings":{"downloadSettings":{"address":"edge.example.test","network":"xhttp"}}}`, false},
		{"other endpoint", `{"xhttpSettings":{"extra":{"downloadSettings":{"address":"other.example.test","port":443,"network":"xhttp"}}}}`, false},
		{"method wins", `{"xhttpSettings":{"extra":{"downloadSettings":{"address":"edge.example.test","port":443,"network":"xhttp","method":"raw"}}}}`, false},
		{"implicit transport", `{"xhttpSettings":{"downloadSettings":{"address":"edge.example.test","port":443}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := `{"network":"xhttp",` + strings.TrimPrefix(tc.settings, "{")
			body := fmt.Sprintf(`{"protocol":"vless","settings":{"address":"edge.example.test","port":443,"id":"test-account"},"streamSettings":%s}`, stream)
			stats, err := walkProxySubscription(context.Background(), []byte(body), subscriptionWalkOptions{}, func(map[string]any) error { return nil })
			if (err == nil) != tc.accept || (stats.EmittedNodes == 1) != tc.accept {
				t.Fatalf("unexpected result: %+v %v", stats, err)
			}
		})
	}
}
