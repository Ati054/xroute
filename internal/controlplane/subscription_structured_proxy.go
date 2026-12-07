package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Ati054/xroute/internal/runtimeconfig"
)

func subscriptionScalarText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return string(typed)
	case int, int64, uint, uint64:
		return fmt.Sprint(value)
	default:
		return ""
	}
}

func subscriptionStructuredField(raw map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := subscriptionScalarText(raw[key]); value != "" {
			return value
		}
	}
	return ""
}

func subscriptionStructuredList(raw any) string {
	if items, ok := raw.([]any); ok {
		values := make([]string, 0, len(items))
		for _, item := range items {
			values = append(values, subscriptionScalarText(item))
		}
		return strings.Join(values, ",")
	}
	return subscriptionScalarText(raw)
}

func structuredProxySubscriptionNode(raw map[string]any) (map[string]any, error) {
	kind := strings.ToLower(subscriptionText(raw["type"]))
	label := subscriptionStructuredField(raw, "tag", "name")
	if subscriptionStructuredField(raw, "detour", "dialer-proxy", "dialer_proxy") != "" {
		return nil, runtimeconfig.ErrXraySubscriptionDependency
	}
	if subscriptionObject(raw["multiplex"])["enabled"] == true || subscriptionObject(raw["smux"])["enabled"] == true {
		return nil, proxySubscriptionLinkError()
	}
	if kind == "wireguard" {
		return structuredWireGuardSubscriptionNode(raw, label)
	}
	if kind == "ss" {
		kind = "shadowsocks"
	}
	if kind == "socks5" {
		kind = "socks"
	}
	if kind == "hy2" {
		kind = "hysteria2"
	}
	if kind != "http" && raw["udp"] == false {
		return nil, proxySubscriptionLinkError()
	}
	host, port := subscriptionStructuredField(raw, "server"), subscriptionStructuredField(raw, "server_port", "port")
	if kind == "hysteria2" && port == "" {
		port = "443"
	}
	if !validReserveHost(host) || port == "" {
		return nil, proxySubscriptionLinkError()
	}
	q, err := structuredSubscriptionStream(raw, kind)
	if err != nil {
		return nil, err
	}
	settings := make(map[string]any)
	endpoint := net.JoinHostPort(host, port)
	switch kind {
	case "vless":
		settings["id"] = subscriptionText(raw["uuid"])
		settings["encryption"] = firstNonEmpty(subscriptionText(raw["encryption"]), "none")
		if flow := subscriptionText(raw["flow"]); flow != "" {
			settings["flow"] = flow
		}
	case "vmess":
		id := subscriptionText(raw["uuid"])
		cipher := firstNonEmpty(subscriptionStructuredField(raw, "security", "cipher"), "auto")
		alterID := subscriptionStructuredField(raw, "alter_id", "alterId")
		if !reserveUUIDPattern.MatchString(id) || !validVMessSubscriptionSecurity(cipher) ||
			alterID != "" && alterID != "0" {
			return nil, proxySubscriptionLinkError()
		}
		settings["id"], settings["security"] = id, cipher
	case "trojan", "shadowsocks":
		settings["password"] = subscriptionText(raw["password"])
		if kind == "shadowsocks" {
			if hasSubscriptionPlugin(raw) {
				return nil, proxySubscriptionLinkError()
			}
			settings["method"] = subscriptionStructuredField(raw, "method", "cipher")
		}
	case "http", "socks":
		version := subscriptionStructuredField(raw, "version")
		if len(subscriptionObject(raw["headers"])) != 0 || kind == "socks" && version != "" && version != "5" {
			return nil, proxySubscriptionLinkError()
		}
		settings["user"], settings["pass"] = subscriptionText(raw["username"]), subscriptionText(raw["password"])
	case "hysteria2":
		if q.Get("security") != "tls" {
			return nil, proxySubscriptionLinkError()
		}
		if err := structuredHysteriaHopQuery(raw, q); err != nil {
			return nil, err
		}
		for _, direction := range []string{"up", "down"} {
			rate := raw[direction+"_mbps"]
			if raw[direction] != nil {
				if rate != nil {
					return nil, proxySubscriptionLinkError()
				}
				rate = raw[direction]
			}
			if rate != nil {
				mbps, err := structuredBandwidthMbps(rate)
				if err != nil {
					return nil, err
				}
				setSubscriptionQuery(q, direction+"mbps", mbps)
			}
		}
		if obfs := subscriptionObject(raw["obfs"]); obfs != nil {
			setSubscriptionQuery(q, "obfs", subscriptionText(obfs["type"]))
			setSubscriptionQuery(q, "obfs-password", subscriptionText(obfs["password"]))
		} else {
			setSubscriptionQuery(q, "obfs", subscriptionText(raw["obfs"]))
			setSubscriptionQuery(q, "obfs-password", subscriptionText(raw["obfs-password"]))
		}
		link := url.URL{Scheme: "hysteria2", User: url.User(subscriptionStructuredField(raw, "password", "auth")), Host: endpoint, RawQuery: q.Encode(), Fragment: label}
		return parseSubscriptionHysteria2Link(link.String(), 0)
	default:
		return nil, proxySubscriptionLinkError()
	}
	return nativeProxyLinkNode(kind, endpoint, label, q, settings)
}

// Mihomo uses decimal SI units; the native outbound takes whole Mbit/s.
var structuredBandwidthPattern = regexp.MustCompile(`^([0-9]+)(?:\s*([KMGT]?)([Bb])ps)?$`)

func structuredBandwidthMbps(raw any) (string, error) {
	parts := structuredBandwidthPattern.FindStringSubmatch(strings.TrimSpace(subscriptionScalarText(raw)))
	if parts == nil {
		return "", proxySubscriptionLinkError()
	}
	value, err := strconv.ParseUint(parts[1], 10, 64)
	scale := uint64(1000000)
	if parts[3] != "" {
		scale = map[string]uint64{"": 1, "K": 1000, "M": 1000000, "G": 1000000000, "T": 1000000000000}[parts[2]]
		if parts[3] == "B" {
			scale *= 8
		}
	}
	if err != nil || value > math.MaxUint64/scale {
		return "", proxySubscriptionLinkError()
	}
	bits := value * scale
	if bits%1000000 != 0 {
		return "", proxySubscriptionLinkError()
	}
	if bits == 0 {
		return "", nil
	}
	return strconv.FormatUint(bits/1000000, 10), nil
}

func structuredSubscriptionStream(raw map[string]any, kind string) (url.Values, error) {
	if subscriptionStructuredField(raw, "client-cert", "client-key", "certificate", "certificate-path", "server_name_regex") != "" ||
		raw["reality-opts"] != nil && kind != "vless" {
		return nil, proxySubscriptionLinkError()
	}
	q := url.Values{}
	if kind == "trojan" || kind == "hysteria2" {
		q.Set("security", "tls")
	}
	if raw["tls"] == false {
		q.Set("security", "none")
	}
	tls := subscriptionObject(raw["tls"])
	if raw["tls"] == true || tls["enabled"] == true {
		q.Set("security", "tls")
	}
	if tls["enabled"] == false {
		q.Set("security", "none")
	}
	for _, field := range []string{"certificate", "certificate_path", "certificate_sha256", "certificate_public_key_sha256",
		"client_certificate", "client_certificate_path", "client_key", "client_key_path", "cipher_suites", "curve_preferences",
		"min_version", "max_version", "disable_sni", "fragment", "record_fragment"} {
		switch v := tls[field].(type) {
		case nil:
			continue
		case string:
			if v == "" {
				continue
			}
		case []any:
			if len(v) == 0 {
				continue
			}
		case bool:
			if !v {
				continue
			}
		}
		return nil, &subscriptionParseError{code: "invalid_node", message: "TLS option cannot be represented: " + field}
	}
	setSubscriptionQuery(q, "sni", firstNonEmpty(subscriptionText(tls["server_name"]), subscriptionStructuredField(raw, "servername", "sni")))
	setSubscriptionQuery(q, "fp", firstNonEmpty(subscriptionText(subscriptionObject(tls["utls"])["fingerprint"]), subscriptionText(raw["client-fingerprint"])))
	setSubscriptionQuery(q, "alpn", firstNonEmpty(subscriptionStructuredList(tls["alpn"]), subscriptionStructuredList(raw["alpn"])))
	setSubscriptionQuery(q, "pcs", subscriptionStructuredList(raw["pinnedPeerCertSha256"]))
	if raw["fingerprint"] != nil || raw["name-cert-verify"] != nil {
		pin, pinOK := raw["fingerprint"].(string)
		name, nameOK := raw["name-cert-verify"].(string)
		if raw["fingerprint"] != nil && !pinOK || raw["name-cert-verify"] != nil && !nameOK {
			return nil, proxySubscriptionLinkError()
		}
		if pin != "" && (strings.TrimSpace(pin) == "" || strings.Contains(pin, ",") || q.Get("pcs") != "") ||
			name != "" && !validReserveHost(name) {
			return nil, proxySubscriptionLinkError()
		}
		if (pin != "" || name != "") && (q.Get("security") != "tls" || raw["reality-opts"] != nil || subscriptionObject(tls["reality"])["enabled"] == true) {
			return nil, proxySubscriptionLinkError()
		}
		setSubscriptionQuery(q, "pcs", pin)
		setSubscriptionQuery(q, "vcn", name)
	}
	if raw["skip-cert-verify"] == true || tls["insecure"] == true {
		q.Set("allowInsecure", "1")
	}
	reality := subscriptionObject(tls["reality"])
	if reality["enabled"] == true || len(subscriptionObject(raw["reality-opts"])) != 0 {
		if kind != "vless" {
			return nil, proxySubscriptionLinkError()
		}
		if reality["enabled"] != true {
			reality = subscriptionObject(raw["reality-opts"])
		}
		q.Set("security", "reality")
		setSubscriptionQuery(q, "pbk", subscriptionStructuredField(reality, "public_key", "public-key"))
		setSubscriptionQuery(q, "sid", subscriptionStructuredField(reality, "short_id", "short-id"))
		if err := validateXraySubscriptionReality(map[string]any{"publicKey": q.Get("pbk"), "shortId": q.Get("sid")}); err != nil {
			return nil, err
		}
	}
	ech, err := structuredSubscriptionECH(raw["ech-opts"], tls["ech"])
	if err != nil || ech != "" && (kind != "vless" || q.Get("security") != "tls") {
		return nil, proxySubscriptionLinkError()
	}
	setSubscriptionQuery(q, "ech", ech)

	options := subscriptionObject(raw["transport"])
	transport := subscriptionText(options["type"])
	if transport == "" && tls == nil {
		transport = subscriptionText(raw["network"])
	}
	if transport == "raw" || transport == "" {
		transport = "tcp"
	}
	if !runtimeconfig.IsNativeSubscriptionTransport(transport) {
		return nil, runtimeconfig.ErrXraySubscriptionTransport
	}
	q.Set("type", transport)
	if options == nil {
		options = subscriptionObject(raw[transport+"-opts"])
	}
	if data := subscriptionStructuredField(options, "max_early_data", "max-early-data", "early_data_header_name", "early-data-header-name"); data != "" && data != "0" {
		return nil, proxySubscriptionLinkError()
	}
	host := subscriptionStructuredList(options["host"])
	for name, value := range subscriptionObject(options["headers"]) {
		if !strings.EqualFold(name, "host") {
			return nil, proxySubscriptionLinkError()
		}
		host = firstNonEmpty(subscriptionStructuredList(value), host)
	}
	setSubscriptionQuery(q, "host", host)
	setSubscriptionQuery(q, "path", subscriptionText(options["path"]))
	setSubscriptionQuery(q, "mode", subscriptionText(options["mode"]))
	setSubscriptionQuery(q, "serviceName", subscriptionStructuredField(options, "service_name", "grpc-service-name"))
	if options["extra"] != nil {
		if transport != "xhttp" || subscriptionObject(options["extra"]) == nil {
			return nil, proxySubscriptionLinkError()
		}
		extra, err := canonicalJSON(options["extra"])
		if err != nil {
			return nil, proxySubscriptionLinkError()
		}
		q.Set("extra", string(extra))
	}
	return q, nil
}

func structuredHysteriaHopQuery(raw map[string]any, query url.Values) error {
	if raw["ports"] != nil && raw["server_ports"] != nil || raw["hop-interval"] != nil && (raw["hop_interval"] != nil || raw["hop_interval_max"] != nil) {
		return proxySubscriptionLinkError()
	}
	if raw["server_ports"] != nil {
		ports, ok := raw["server_ports"].([]any)
		if !ok || len(ports) == 0 {
			return proxySubscriptionLinkError()
		}
		query.Set("ports", subscriptionStructuredList(ports))
	} else if raw["ports"] != nil {
		query.Set("ports", subscriptionScalarText(raw["ports"]))
	}
	if raw["hop-interval"] != nil {
		query.Set("hop-interval", subscriptionScalarText(raw["hop-interval"]))
	}
	if raw["hop_interval"] != nil || raw["hop_interval_max"] != nil {
		seconds := func(value any) (string, error) {
			duration, err := time.ParseDuration(subscriptionText(value))
			if err != nil || duration <= 0 || duration%time.Second != 0 {
				return "", proxySubscriptionLinkError()
			}
			return strconv.FormatInt(int64(duration/time.Second), 10), nil
		}
		minimum, err := seconds(raw["hop_interval"])
		if err != nil {
			return err
		}
		if raw["hop_interval_max"] != nil {
			maximum, err := seconds(raw["hop_interval_max"])
			if err != nil {
				return err
			}
			minimum += "-" + maximum
		}
		query.Set("hop-interval", minimum)
	}
	return nil
}

func setSubscriptionQuery(query url.Values, key, value string) {
	if value != "" {
		query.Set(key, value)
	}
}

func structuredWireGuardSubscriptionNode(raw map[string]any, label string) (map[string]any, error) {
	if raw["system"] == true || raw["system_interface"] == true || raw["udp"] == false ||
		subscriptionStructuredField(raw, "network", "bind_interface") != "" {
		return nil, proxySubscriptionLinkError()
	}
	peer := raw
	if raw["peers"] != nil {
		peers := objects(raw["peers"])
		if len(peers) != 1 {
			return nil, proxySubscriptionLinkError()
		}
		peer = peers[0]
	}
	address := firstNonEmpty(subscriptionStructuredList(raw["local_address"]), subscriptionStructuredList(raw["address"]))
	if raw["private-key"] != nil {
		address = strings.Trim(strings.Join([]string{subscriptionText(raw["ip"]), subscriptionText(raw["ipv6"])}, ","), ",")
	}
	host := subscriptionStructuredField(peer, "server", "address")
	port := subscriptionStructuredField(peer, "server_port", "port")
	client := map[string]any{"secretKey": subscriptionStructuredField(raw, "private-key", "private_key")}
	target := map[string]any{
		"endpoint":  net.JoinHostPort(host, port),
		"publicKey": subscriptionStructuredField(peer, "public-key", "public_key", "peer_public_key"),
	}
	if !addWireGuardSubscriptionAddresses(client, "address", address) || !validReserveHost(host) {
		return nil, proxySubscriptionLinkError()
	}
	if key := subscriptionStructuredField(peer, "pre-shared-key", "pre_shared_key"); key != "" {
		target["preSharedKey"] = key
	}
	if allowed := firstNonEmpty(subscriptionStructuredList(peer["allowed_ips"]), subscriptionStructuredList(peer["allowed-ips"])); allowed != "" {
		if !addWireGuardSubscriptionAddresses(target, "allowedIPs", allowed) {
			return nil, proxySubscriptionLinkError()
		}
	}
	if dns := subscriptionStructuredList(raw["dns"]); dns != "" && !addWireGuardSubscriptionAddresses(client, "remoteDNS", dns) {
		return nil, proxySubscriptionLinkError()
	}
	if keepalive := subscriptionStructuredField(peer, "persistent_keepalive_interval", "persistent-keepalive"); keepalive != "" {
		value, err := strconv.ParseUint(keepalive, 10, 16)
		if err != nil {
			return nil, proxySubscriptionLinkError()
		}
		target["keepAlive"] = value
	}
	if mtu := subscriptionStructuredField(raw, "mtu"); mtu != "" {
		value, err := strconv.ParseUint(mtu, 10, 16)
		if err != nil || value == 0 {
			return nil, proxySubscriptionLinkError()
		}
		client["mtu"] = value
	}
	if reserved := firstNonEmpty(subscriptionStructuredList(peer["reserved"]), subscriptionStructuredList(raw["reserved"])); reserved != "" {
		parts := strings.Split(reserved, ",")
		if len(parts) != 3 {
			return nil, proxySubscriptionLinkError()
		}
		var values []int
		for _, part := range parts {
			value, err := strconv.ParseUint(strings.TrimSpace(part), 10, 8)
			if err != nil {
				return nil, proxySubscriptionLinkError()
			}
			values = append(values, int(value))
		}
		client["reserved"] = values
	}
	client["peers"] = []any{target}
	return xraySubscriptionNode(map[string]any{"protocol": "wireguard", "tag": label, "settings": client}, "")
}

func readSubscriptionXHTTPExtra(query url.Values) (map[string]any, error) {
	values, present := query["extra"]
	if !present {
		return nil, nil
	}
	if !strings.EqualFold(query.Get("type"), "xhttp") || len(values) != 1 || len(values[0]) > runtimeconfig.MaxXraySubscriptionOutboundBytes {
		return nil, proxySubscriptionLinkError()
	}
	value, err := decodeSubscriptionJSON(context.Background(), []byte(values[0]), 4096)
	extra := subscriptionObject(value)
	if err != nil || extra == nil {
		return nil, proxySubscriptionLinkError()
	}
	return extra, nil
}
