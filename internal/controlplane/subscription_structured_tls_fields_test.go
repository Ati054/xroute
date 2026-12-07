package controlplane

import (
	"strings"
	"testing"
)

func TestStructuredMihomoTLSAndBandwidth(t *testing.T) {
	pin := strings.Repeat("AB:", 31) + "AB"
	raw := map[string]any{
		"type": "hysteria2", "server": "hy.example.test", "port": 443, "password": "fixture",
		"fingerprint": pin, "name-cert-verify": "verify.example.test", "sni": "outer.example.test",
		"up": "30 Mbps", "down": "25 MBps",
	}
	node, err := structuredProxySubscriptionNode(raw)
	if err != nil {
		t.Fatal(err)
	}
	tls := subscriptionObject(node["tls"])
	if tls["pinned_peer_cert_sha256"] != strings.Repeat("ab", 32) || tls["verify_peer_cert_by_name"] != "verify.example.test" || tls["server_name"] != "outer.example.test" {
		t.Fatal("lost TLS pin, verification name or SNI")
	}
	if node["up_mbps"] != 30 || node["down_mbps"] != 200 {
		t.Fatal("incorrect Hysteria 2 bandwidth")
	}
	for _, invalid := range []any{"500 Kbps", "invalid", "18446744073709551615 Tbps"} {
		raw["up"] = invalid
		if _, err := structuredProxySubscriptionNode(raw); err == nil {
			t.Errorf("accepted unrepresentable up %v", invalid)
		}
	}
	raw["up"] = 0
	node, err = structuredProxySubscriptionNode(raw)
	if err != nil || node["up_mbps"] != nil {
		t.Fatal("zero must leave the bandwidth unset")
	}
}

func TestStructuredTLSRejectsUnsupportedPeerPolicy(t *testing.T) {
	for _, field := range []string{"certificate_sha256", "client_certificate", "client_key_path", "disable_sni", "min_version", "fragment"} {
		t.Run(field, func(t *testing.T) {
			_, err := structuredSubscriptionStream(map[string]any{"tls": map[string]any{"enabled": true, field: true}}, "trojan")
			if err == nil {
				t.Fatal("TLS constraint was silently dropped")
			}
		})
	}
}
