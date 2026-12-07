package controlplane

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Ati054/xroute/internal/runtimeconfig"
)

var subscriptionLinkSchemes = [...]string{"vless", "hysteria2", "hy2", "vmess", "trojan", "ss", "http", "https", "socks", "socks5", "wireguard"}

func subscriptionLinkScheme(link string) string {
	scheme, _, hasScheme := strings.Cut(link, "://")
	if hasScheme && len(scheme) <= len("hysteria2") {
		scheme = strings.ToLower(scheme)
		if slices.Contains(subscriptionLinkSchemes[:], scheme) {
			return scheme
		}
	}
	return ""
}

func proxySubscriptionLinkError() error {
	return &subscriptionParseError{code: "invalid_node", message: "Invalid or unsupported proxy subscription node."}
}

func nativeProxyLinkNode(protocol, endpoint, label string, query url.Values, settings map[string]any) (map[string]any, error) {
	host, portText, err := net.SplitHostPort(endpoint)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil || port < 1 || port > 65535 {
		return nil, proxySubscriptionLinkError()
	}
	if security := query.Get("security"); security != "" && security != "tls" && security != "none" && (security != "reality" || protocol != "vless") {
		return nil, proxySubscriptionLinkError()
	}
	if query.Get("flow") != "" && protocol != "vless" {
		return nil, proxySubscriptionLinkError()
	}
	synthetic := url.URL{Scheme: "vless", User: url.User("11111111-1111-4111-8111-111111111111"), Host: endpoint, RawQuery: query.Encode(), Fragment: label}
	normalized, _, err := parseProviderVLESSLink(synthetic.String(), "node")
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	extra, err := readSubscriptionXHTTPExtra(query)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(query.Get("type"), "xhttp") && (query.Has("x_padding_bytes") || query.Has("xPaddingBytes")) {
		if extra == nil {
			extra = make(map[string]any)
		}
		if _, exists := extra["xPaddingBytes"]; !exists {
			extra["xPaddingBytes"] = subscriptionObject(normalized["transport"])["x_padding_bytes"]
		}
	}
	stream, err := runtimeconfig.ConvertXrayStream(normalized, false, extra, nil)
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	if values, present := query["fm"]; present {
		if len(values) != 1 || len(values[0]) > runtimeconfig.MaxXraySubscriptionOutboundBytes {
			return nil, proxySubscriptionLinkError()
		}
		decoded, err := decodeSubscriptionJSON(context.Background(), []byte(values[0]), 4096)
		mask := subscriptionObject(decoded)
		if err != nil || !subscriptionLinkTCPFragment(mask) {
			return nil, proxySubscriptionLinkError()
		}
		stream["finalmask"] = mask
	}
	if ech := query.Get("ech"); ech != "" {
		if protocol != "vless" || stream["security"] != "tls" {
			return nil, proxySubscriptionLinkError()
		}
		subscriptionObject(stream["tlsSettings"])["echConfigList"] = ech
	}
	if query.Get("headerType") == "http" {
		if query.Get("type") != "tcp" && !(protocol == "vless" && query.Get("type") == "") {
			return nil, proxySubscriptionLinkError()
		}
		paths := []string{firstNonEmpty(query.Get("path"), "/")}
		hosts := []string{firstNonEmpty(query.Get("host"), host)}
		if protocol == "vless" {
			paths = strings.Split(paths[0], ",")
			hosts = strings.Split(hosts[0], ",")
		}
		header := map[string]any{"type": "http", "request": map[string]any{
			"path":    paths,
			"headers": map[string]any{"Host": hosts},
		}}
		stream["rawSettings"] = map[string]any{"header": header}
	}
	settings["address"], settings["port"] = host, port
	node, err := xraySubscriptionNode(map[string]any{"protocol": protocol, "tag": label, "settings": settings, "streamSettings": stream}, "")
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	if city := cleanSubscriptionLocation(query.Get("city")); city != "" {
		node["city"], node["city_source"] = city, "explicit"
	}
	return node, nil
}

// Only the self-contained TCP fragment mask is admitted from share links.
// Other mask types may need a separate destination, socket or local resource.
func subscriptionLinkTCPFragment(mask map[string]any) bool {
	items, _ := mask["tcp"].([]any)
	if len(mask) != 1 || len(items) != 1 {
		return false
	}
	entry := subscriptionObject(items[0])
	settings := subscriptionObject(entry["settings"])
	if len(entry) != 2 || entry["type"] != "fragment" || len(settings) == 0 {
		return false
	}
	for key, value := range settings {
		switch key {
		case "packets":
			packets, ok := value.(string)
			if !ok || packets != "" && !strings.EqualFold(packets, "tlshello") && !subscriptionFragmentRange(value, 1) {
				return false
			}
		case "length", "delay", "maxSplit":
			minimum := uint64(0)
			if key == "length" {
				minimum = 1
			}
			if !subscriptionFragmentRange(value, minimum) {
				return false
			}
		case "lengths", "delays":
			items, ok := value.([]any)
			if !ok || len(items) == 0 {
				return false
			}
			for i, entry := range items {
				minimum := uint64(0)
				if key == "lengths" && i == len(items)-1 {
					minimum = 1
				}
				if !subscriptionFragmentRange(entry, minimum) {
					return false
				}
			}
		default:
			return false
		}
	}
	return settings["length"] != nil || settings["lengths"] != nil
}

func subscriptionFragmentRange(value any, minimum uint64) bool {
	start, end, pair := strings.Cut(subscriptionScalarText(value), "-")
	first, err := strconv.ParseUint(start, 10, 31)
	if err != nil || first < minimum {
		return false
	}
	if !pair {
		return true
	}
	last, err := strconv.ParseUint(end, 10, 31)
	return err == nil && first <= last
}

func parseAdditionalSubscriptionLink(link, scheme string) (map[string]any, error) {
	switch scheme {
	case "vmess":
		return parseVMessSubscriptionLink(link)
	case "ss":
		return parseShadowsocksSubscriptionLink(link)
	case "wireguard":
		return parseWireGuardSubscriptionLink(link)
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Path != "" && parsed.Path != "/" || !validReserveHost(parsed.Hostname()) {
		return nil, proxySubscriptionLinkError()
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	protocol, port := "http", parsed.Port()
	settings := make(map[string]any)
	switch scheme {
	case "trojan":
		protocol = "trojan"
		if parsed.User == nil {
			return nil, proxySubscriptionLinkError()
		}
		password := parsed.User.Username()
		if suffix, exists := parsed.User.Password(); exists {
			password += ":" + suffix
		}
		settings["password"] = password
		port = firstNonEmpty(port, "443")
		if query.Get("security") == "" {
			query.Set("security", "tls")
		}
	case "socks", "socks5":
		protocol = "socks"
		port = firstNonEmpty(port, "1080")
	case "https":
		if security := query.Get("security"); security != "" && security != "tls" {
			return nil, proxySubscriptionLinkError()
		}
		port = firstNonEmpty(port, "443")
		query.Set("security", "tls")
	case "http":
		port = firstNonEmpty(port, "80")
	default:
		return nil, proxySubscriptionLinkError()
	}
	if protocol != "trojan" && parsed.User != nil {
		password, _ := parsed.User.Password()
		if parsed.User.Username() == "" {
			return nil, proxySubscriptionLinkError()
		}
		settings["user"], settings["pass"] = parsed.User.Username(), password
	}
	return nativeProxyLinkNode(protocol, net.JoinHostPort(parsed.Hostname(), port), parsed.Fragment, query, settings)
}

func parseVMessSubscriptionLink(link string) (map[string]any, error) {
	payload := link[len("vmess://"):]
	if strings.Contains(payload, "@") {
		parsed, err := url.Parse(link)
		if err != nil || parsed.User == nil || parsed.Path != "" && parsed.Path != "/" {
			return nil, proxySubscriptionLinkError()
		}
		_, hasPassword := parsed.User.Password()
		query, err := url.ParseQuery(parsed.RawQuery)
		if hasPassword || err != nil || !reserveUUIDPattern.MatchString(parsed.User.Username()) {
			return nil, proxySubscriptionLinkError()
		}
		security := firstNonEmpty(query.Get("encryption"), "auto")
		if !validVMessSubscriptionSecurity(security) || query.Get("alterId") != "" && query.Get("alterId") != "0" {
			return nil, proxySubscriptionLinkError()
		}
		query.Del("encryption")
		query.Del("alterId")
		return nativeProxyLinkNode("vmess", parsed.Host, parsed.Fragment, query, map[string]any{"id": parsed.User.Username(), "security": security})
	}
	decoded, err := decodeSubscriptionBase64(payload)
	if err != nil || len(decoded) > 64<<10 {
		return nil, proxySubscriptionLinkError()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(decoded, &fields) != nil {
		return nil, proxySubscriptionLinkError()
	}
	get := func(key string) string {
		var text string
		if json.Unmarshal(fields[key], &text) == nil {
			return text
		}
		var number json.Number
		if json.Unmarshal(fields[key], &number) == nil {
			return number.String()
		}
		return ""
	}
	id, security := get("id"), firstNonEmpty(get("scy"), "auto")
	if !reserveUUIDPattern.MatchString(id) || !validVMessSubscriptionSecurity(security) || get("aid") != "" && get("aid") != "0" {
		return nil, proxySubscriptionLinkError()
	}
	q := url.Values{"type": {firstNonEmpty(get("net"), "tcp")}}
	if raw, present := fields["fm"]; present {
		if text := get("fm"); text != "" {
			q.Set("fm", text)
		} else {
			q.Set("fm", string(raw))
		}
	}
	for _, field := range []string{"host", "path", "sni", "alpn", "fp", "insecure", "allowInsecure", "pcs", "vcn", "city"} {
		if value := get(field); value != "" {
			q.Set(field, value)
		}
	}
	q.Set("security", get("tls"))
	if q.Get("type") == "grpc" {
		q.Set("serviceName", get("path"))
	}
	if header := get("type"); header != "" && header != "none" {
		if header != "http" || q.Get("type") != "tcp" {
			return nil, proxySubscriptionLinkError()
		}
		q.Set("headerType", header)
	}
	return nativeProxyLinkNode("vmess", net.JoinHostPort(get("add"), get("port")), get("ps"), q, map[string]any{"id": id, "security": security})
}

func validVMessSubscriptionSecurity(value string) bool {
	return value == "auto" || value == "aes-128-gcm" || value == "chacha20-poly1305"
}

func parseShadowsocksSubscriptionLink(link string) (map[string]any, error) {
	rest, fragment, _ := strings.Cut(link[len("ss://"):], "#")
	if !strings.Contains(rest, "@") {
		decoded, err := decodeSubscriptionBase64(rest)
		if err != nil {
			return nil, proxySubscriptionLinkError()
		}
		rest = string(decoded)
	}
	at := strings.LastIndex(rest, "@")
	if at < 1 {
		return nil, proxySubscriptionLinkError()
	}
	auth, err := url.PathUnescape(rest[:at])
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	method, password, ok := strings.Cut(auth, ":")
	if !ok {
		decoded, err := decodeSubscriptionBase64(auth)
		if err != nil {
			return nil, proxySubscriptionLinkError()
		}
		method, password, ok = strings.Cut(string(decoded), ":")
	}
	endpoint, err := url.Parse("ss://" + rest[at+1:])
	if err != nil || endpoint.User != nil || endpoint.Path != "" && endpoint.Path != "/" || !ok {
		return nil, proxySubscriptionLinkError()
	}
	q, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil || q.Has("prefix") || q.Has("fm") || q.Get("plugin") != "" || q.Get("plugin_opts") != "" {
		return nil, proxySubscriptionLinkError()
	}
	label, err := url.PathUnescape(fragment)
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	return nativeProxyLinkNode("shadowsocks", endpoint.Host, label, nil, map[string]any{"method": strings.ToLower(method), "password": password})
}

func parseWireGuardSubscriptionLink(link string) (map[string]any, error) {
	u, err := url.Parse(link)
	if err != nil || u.User == nil || u.Path != "" && u.Path != "/" {
		return nil, proxySubscriptionLinkError()
	}
	if _, has := u.User.Password(); has {
		return nil, proxySubscriptionLinkError()
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	for key, values := range q {
		switch key {
		case "publickey", "address", "mtu", "reserved", "allowinsecure", "presharedkey":
			if len(values) == 1 {
				continue
			}
		}
		return nil, proxySubscriptionLinkError()
	}
	private, privateErr := decodeSubscriptionBase64(u.User.Username())
	public, publicErr := decodeSubscriptionBase64(q.Get("publickey"))
	if privateErr != nil || publicErr != nil || len(private) != 32 || len(public) != 32 {
		return nil, proxySubscriptionLinkError()
	}
	address := strings.Split(q.Get("address"), ",")
	for _, local := range address {
		addr, ipErr := netip.ParseAddr(local)
		if _, prefixErr := netip.ParsePrefix(local); (ipErr != nil || addr.Zone() != "") && prefixErr != nil {
			return nil, proxySubscriptionLinkError()
		}
	}
	peer := map[string]any{"endpoint": u.Host, "publicKey": base64.StdEncoding.EncodeToString(public)}
	if key := q.Get("presharedkey"); key != "" {
		peer["preSharedKey"] = key
	}
	settings := map[string]any{"secretKey": base64.StdEncoding.EncodeToString(private), "address": address, "peers": []any{peer}}
	if raw := q.Get("mtu"); raw != "" {
		mtu, err := strconv.Atoi(raw)
		if err != nil || mtu < 1 || mtu > 65535 {
			return nil, proxySubscriptionLinkError()
		}
		settings["mtu"] = mtu
	}
	if raw := q.Get("reserved"); raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) != 3 {
			return nil, proxySubscriptionLinkError()
		}
		var reserved []int
		for _, part := range parts {
			number, err := strconv.ParseUint(strings.TrimSpace(part), 10, 8)
			if err != nil {
				return nil, proxySubscriptionLinkError()
			}
			reserved = append(reserved, int(number))
		}
		settings["reserved"] = reserved
	}
	return xraySubscriptionNode(map[string]any{"protocol": "wireguard", "tag": u.Fragment, "settings": settings}, "")
}
