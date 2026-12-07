package controlplane

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestSubscriptionShareLinkFinalMask(t *testing.T) {
	const mask = `{"tcp":[{"type":"fragment","settings":{"packets":"tlshello","length":"20-32","delay":"1-2"}}]}`
	for _, protocol := range []string{"vless", "vmess"} {
		t.Run(protocol, func(t *testing.T) {
			link := protocol + "://" + catalogIntegrationUUID + "@edge.example.test:443?security=tls&fm=" + url.QueryEscape(mask)
			stats, err := walkProxySubscription(context.Background(), []byte(link), subscriptionWalkOptions{}, func(node map[string]any) error {
				var definition struct {
					Protocol       string
					StreamSettings struct {
						FinalMask json.RawMessage
					}
				}
				if err := json.Unmarshal([]byte(subscriptionText(node["_native_xray"])), &definition); err != nil {
					return err
				}
				var got, want map[string]any
				if json.Unmarshal(definition.StreamSettings.FinalMask, &got) != nil || json.Unmarshal([]byte(mask), &want) != nil ||
					!equalJSONObject(got, want) || definition.Protocol != protocol {
					t.Fatal("FinalMask was lost or changed")
				}
				return nil
			})
			if err != nil || stats.EmittedNodes != 1 {
				t.Fatalf("FinalMask import failed: %+v %v", stats, err)
			}
		})
	}
	for _, query := range []string{"fm=invalid", "fm=null", "fm=" + url.QueryEscape(`{"udp":[]}`),
		"fm=" + url.QueryEscape(mask) + "&fm=" + url.QueryEscape(mask)} {
		if _, err := parseSubscriptionLine("vless://"+catalogIntegrationUUID+"@edge.example.test:443?"+query, 0); err == nil {
			t.Fatal("accepted a link with an unsupported or ambiguous mask")
		}
	}
}

func TestSubscriptionShadowsocksPrefixRequiresSupport(t *testing.T) {
	const endpoint = "ss://aes-128-gcm:test-password@edge.example.test:8388/?outline=1"
	if _, err := parseSubscriptionLine(endpoint, 0); err != nil {
		t.Fatalf("ordinary Outline static key: %v", err)
	}
	if _, err := parseSubscriptionLine(endpoint+"&prefix=example", 0); err == nil {
		t.Fatal("import silently dropped the requested Shadowsocks prefix")
	}
}

func TestSubscriptionXrayHashComments(t *testing.T) {
	profile := "#" + strings.Repeat("x", 5000) + "\r\n" + `{
		"server": "edge.example.test", # comment after a field
		"server_port": 8388,
		"password": "test#account//local",
		"method": "chacha20-ietf-poly1305",
	} # trailing comment`
	for _, body := range []string{profile, base64.StdEncoding.EncodeToString([]byte(profile))} {
		nodes, err := parseProxySubscription([]byte(body), 1)
		if err != nil || len(nodes) != 1 || !strings.Contains(subscriptionText(nodes[0]["_native_xray"]), "test#account//local") {
			t.Fatalf("hash-commented profile or quoted password changed: %v", err)
		}
	}
}

func TestSubscriptionVLESSXHTTPExtra(t *testing.T) {
	const extra = `{"headers":{"X-Example":"fixture"},"downloadSettings":{"address":"edge.example.test","port":8443,"network":"xhttp"}}`
	link := "vless://" + catalogIntegrationUUID + "@edge.example.test:443?"
	node, err := parseSubscriptionLine(link+"type=xhttp&xPaddingBytes=80-100&extra="+url.QueryEscape(extra), 0)
	if err != nil {
		t.Fatal(err)
	}
	var outbound struct {
		StreamSettings struct {
			XHTTPSettings struct {
				Extra map[string]any
			}
		}
	}
	if err := json.Unmarshal([]byte(subscriptionText(node["_native_xray"])), &outbound); err != nil {
		t.Fatal(err)
	}
	got := outbound.StreamSettings.XHTTPSettings.Extra
	if got["xPaddingBytes"] != "80-100" || subscriptionObject(got["headers"])["X-Example"] != "fixture" ||
		subscriptionObject(got["downloadSettings"])["port"] != float64(8443) {
		t.Fatal("XHTTP download, headers or padding changed during import")
	}
	for _, query := range []string{
		"type=xhttp&extra=" + url.QueryEscape(strings.ReplaceAll(extra, "edge.example.test", "download.example.test")),
		"type=xhttp&extra=" + url.QueryEscape(`{"headers":{},"headers":{}}`),
		"type=xhttp&extra=%7B%7D&extra=%7B%7D", "type=xhttp&extra=", "type=ws&extra=%7B%7D",
	} {
		if _, err := parseSubscriptionLine(link+query, 0); err == nil {
			t.Fatal("accepted ambiguous or unrepresentable XHTTP extra")
		}
	}
	if _, _, err := parseReserveVLESSLink(link+"fm="+url.QueryEscape(`{"tcp":[{"type":"fragment","settings":{"length":"20-32"}}]}`), "node"); err == nil {
		t.Fatal("independent reserve silently dropped FinalMask")
	}
}
