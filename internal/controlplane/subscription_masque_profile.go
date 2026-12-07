package controlplane

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/netip"
	"strings"
)

// Import an already configured MASQUE device. Account credentials, API
// tokens and other device metadata do not enter the Xray catalog.
func subscriptionMASQUEProfile(profile map[string]any) (map[string]any, error) {
	for _, key := range []string{"protocol", "type", "outbounds", "routing", "proxies", "servers", "endpoints"} {
		if profile[key] != nil {
			return nil, subscriptionContentError()
		}
	}
	privateDER, err := decodeSubscriptionBase64(subscriptionText(profile["private_key"]))
	if err != nil {
		return nil, subscriptionContentError()
	}
	privateKey, err := x509.ParseECPrivateKey(privateDER)
	if err != nil {
		parsed, _ := x509.ParsePKCS8PrivateKey(privateDER)
		privateKey, _ = parsed.(*ecdsa.PrivateKey)
	}
	if privateKey == nil || privateKey.Curve != elliptic.P256() {
		return nil, subscriptionContentError()
	}
	privateDER, err = x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return nil, subscriptionContentError()
	}
	encodedPublic := subscriptionText(profile["endpoint_pub_key"])
	var publicDER []byte
	if block, rest := pem.Decode([]byte(encodedPublic)); block != nil {
		if !strings.HasPrefix(encodedPublic, "-----BEGIN PUBLIC KEY-----") || block.Type != "PUBLIC KEY" || strings.TrimSpace(string(rest)) != "" {
			return nil, subscriptionContentError()
		}
		publicDER = block.Bytes
	} else {
		publicDER, _ = decodeSubscriptionBase64(encodedPublic)
	}
	parsed, err := x509.ParsePKIXPublicKey(publicDER)
	publicKey, ok := parsed.(*ecdsa.PublicKey)
	if err != nil || !ok || publicKey.Curve != elliptic.P256() {
		return nil, subscriptionContentError()
	}
	var endpoint string
	var addresses []string
	for _, family := range []struct {
		suffix string
		ipv4   bool
	}{{"v4", true}, {"v6", false}} {
		if value := subscriptionText(profile["endpoint_"+family.suffix]); value != "" {
			ip, err := netip.ParseAddr(value)
			if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.Is4() != family.ipv4 || ip.Is4In6() {
				return nil, subscriptionContentError()
			}
			if endpoint == "" {
				endpoint = ip.String()
			}
		}
		if value := subscriptionText(profile["ip"+family.suffix]); value != "" {
			ip, err := netip.ParseAddr(value)
			if err != nil && strings.Contains(value, "/") {
				var prefix netip.Prefix
				prefix, err = netip.ParsePrefix(value)
				ip = prefix.Addr()
			}
			if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.Is4() != family.ipv4 || ip.Is4In6() {
				return nil, subscriptionContentError()
			}
			addresses = append(addresses, netip.PrefixFrom(ip, ip.BitLen()).String())
		}
	}
	if endpoint == "" || len(addresses) == 0 {
		return nil, subscriptionContentError()
	}
	return map[string]any{"outbounds": []any{map[string]any{
		"tag": "Cloudflare WARP", "protocol": "masque",
		"settings": map[string]any{"address": endpoint, "port": 443},
		"streamSettings": map[string]any{
			"network": "masque", "security": "tls",
			"tlsSettings": map[string]any{"serverName": "consumer-masque.cloudflareclient.com", "alpn": []string{"h3"}},
			"masqueSettings": map[string]any{"host": "cloudflareaccess.com", "warp": map[string]any{
				"privateKey": base64.StdEncoding.EncodeToString(privateDER),
				"publicKey":  base64.StdEncoding.EncodeToString(publicDER),
				"address":    addresses,
			}},
		},
	}}}, nil
}
