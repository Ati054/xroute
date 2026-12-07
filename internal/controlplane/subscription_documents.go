package controlplane

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

func subscriptionObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func recognizedStructuredSubscription(body []byte) bool {
	body = skipSubscriptionHashComments(body)
	if len(body) == 0 {
		return false
	}
	if body[0] == '{' || body[0] == '[' || bytes.HasPrefix(body, []byte("//")) ||
		bytes.HasPrefix(body, []byte("/*")) || asciiSchemeAt(body, 0, "vpn://") {
		return true
	}
	seenMapping := false
	for len(body) != 0 {
		line, rest, _ := bytes.Cut(body, []byte("\n"))
		indented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		line = bytes.TrimSpace(line)
		switch {
		case len(line) == 0 || line[0] == '#' || bytes.Equal(line, []byte("---")):
			body = rest
			continue
		case bytes.EqualFold(line, []byte("[Interface]")):
			return true
		case bytes.HasPrefix(line, []byte("proxies:")), bytes.HasPrefix(line, []byte("proxy-providers:")), bytes.HasPrefix(line, []byte("outbounds:")), bytes.HasPrefix(line, []byte("endpoints:")):
			return true
		case seenMapping && (indented || bytes.HasPrefix(line, []byte("- "))):
			// A full profile often starts with DNS or listener settings. Items
			// in those YAML blocks need not include a colon or proxy scheme.
		default:
			// A YAML configuration can start with ordinary root settings.
			key, value, ok := bytes.Cut(line, []byte(":"))
			if !ok || bytes.HasPrefix(value, []byte("//")) || len(bytes.TrimSpace(key)) == 0 {
				return false
			}
			seenMapping = true
		}
		body = rest
	}
	return false
}

func decodeStructuredSubscription(ctx context.Context, body []byte, maxBytes, budget int) (any, error) {
	body = skipSubscriptionHashComments(body)
	if first := firstSubscriptionConfigLine(body); strings.EqualFold(first, "[Interface]") {
		return wireGuardSubscriptionDocument(body)
	}
	if asciiSchemeAt(body, 0, "vpn://") {
		plain, err := decodeAmneziaSubscription(ctx, body, maxBytes, budget)
		if err != nil {
			return nil, err
		}
		body = skipSubscriptionHashComments(trimSubscriptionDocument(plain))
	}
	if len(body) == 0 {
		return nil, subscriptionContentError()
	}
	var root any
	var err error
	if body[0] == '{' || body[0] == '[' || body[0] == '/' {
		root, err = decodeSubscriptionJSON(ctx, normalizeSubscriptionJSONC(body), budget)
	} else {
		root, err = decodeSubscriptionYAML(ctx, body, budget)
	}
	if err != nil {
		return nil, err
	}
	document := subscriptionObject(root)
	if document["endpoint_pub_key"] != nil {
		return subscriptionMASQUEProfile(document)
	}
	if servers, ok := document["servers"]; ok {
		return sip008SubscriptionDocument(document, servers)
	}
	if document["type"] == nil && document["protocol"] == nil && document["server"] != nil && document["server_port"] != nil &&
		document["password"] != nil && document["method"] != nil {
		// Outline's simple dynamic access key contains exactly these four
		// fields. A prefix, plugin or transport can change how it connects.
		if len(document) != 4 {
			return nil, &subscriptionParseError{code: "unsupported_nodes", message: "Unsupported Outline access key options."}
		}
		return shadowsocksSubscriptionOutbound(document), nil
	}
	return root, nil
}

func decodeSubscriptionJSON(ctx context.Context, body []byte, budget int) (any, error) {
	decoder := json.NewDecoder(subscriptionContextReader{ctx: ctx, reader: bytes.NewReader(body)})
	decoder.UseNumber()
	root, err := readXraySubscriptionJSON(ctx, decoder, 0, &budget)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, subscriptionContentError()
	}
	if _, end := decoder.Token(); end != io.EOF {
		return nil, subscriptionContentError()
	}
	return root, nil
}

func skipSubscriptionHashComments(body []byte) []byte {
	for len(body) != 0 && body[0] == '#' {
		end := bytes.IndexAny(body, "\r\n")
		if end < 0 {
			return nil
		}
		body = bytes.TrimSpace(body[end+1:])
	}
	return body
}

// JSONC is commonly produced by Xray clients. Ignore comments and a trailing
// comma without touching URL strings, credentials, or the strict JSON checks.
func normalizeSubscriptionJSONC(text []byte) []byte {
	if json.Valid(text) {
		return text
	}
	out := make([]byte, 0, len(text))
	quoted := false
	last, previous := -1, -1
	for index := 0; index < len(text); index++ {
		value := text[index]
		if quoted {
			out = append(out, value)
			if value == '\\' && index+1 < len(text) {
				index++
				out = append(out, text[index])
			} else if value == '"' {
				quoted = false
				last = len(out) - 1
			}
			continue
		}
		if value == '#' || (value == '/' && index+1 < len(text) && text[index+1] == '/') {
			end := bytes.IndexAny(text[index:], "\r\n")
			if end < 0 {
				index = len(text)
			} else {
				index += end
			}
			out = append(out, ' ')
			continue
		}
		if value == '/' && index+1 < len(text) && text[index+1] == '*' {
			end := bytes.Index(text[index+2:], []byte("*/"))
			if end < 0 {
				return text
			}
			index += 3 + end
			out = append(out, ' ')
			continue
		}
		if (value == '}' || value == ']') && last >= 0 && out[last] == ',' && previous >= 0 &&
			out[previous] != '{' && out[previous] != '[' && out[previous] != ',' {
			out[last] = ' '
		}
		if value == '"' {
			quoted = true
		}
		if value != ' ' && value != '\t' && value != '\r' && value != '\n' {
			previous, last = last, len(out)
		}
		out = append(out, value)
	}
	return bytes.TrimSpace(out)
}

func decodeSubscriptionYAML(ctx context.Context, body []byte, budget int) (any, error) {
	if len(body) > 2<<20 {
		return nil, subscriptionResourceError()
	}
	decoder := yaml.NewDecoder(subscriptionContextReader{ctx: ctx, reader: bytes.NewReader(body)})
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil || len(document.Content) != 1 {
		return nil, subscriptionContentError()
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, subscriptionContentError()
	}
	root, err := subscriptionYAMLValue(ctx, document.Content[0], 0, &budget)
	if err != nil {
		return nil, err
	}
	config := subscriptionObject(root)
	if config["proxies"] == nil && config["proxy-providers"] == nil && config["outbounds"] == nil && config["endpoints"] == nil {
		return nil, subscriptionContentError()
	}
	return root, nil
}

func subscriptionYAMLValue(ctx context.Context, node *yaml.Node, depth int, budget *int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > 64 || *budget <= 0 {
		return nil, subscriptionResourceError()
	}
	*budget = *budget - 1
	switch node.Kind {
	case yaml.MappingNode:
		result := make(map[string]any, len(node.Content)/2)
		seen := make(map[string]bool, len(node.Content)/2)
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			name := strings.ToLower(key.Value)
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || seen[name] {
				return nil, subscriptionContentError()
			}
			seen[name] = true
			value, err := subscriptionYAMLValue(ctx, node.Content[index+1], depth+1, budget)
			if err != nil {
				return nil, err
			}
			result[key.Value] = value
		}
		return result, nil
	case yaml.SequenceNode:
		result := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := subscriptionYAMLValue(ctx, child, depth+1, budget)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	case yaml.ScalarNode:
		switch node.ShortTag() {
		case "!!str", "!!timestamp":
			return node.Value, nil
		case "!!null":
			return nil, nil
		case "!!bool", "!!int", "!!float":
			var value any
			if err := node.Decode(&value); err == nil {
				return value, nil
			}
		}
	case yaml.AliasNode:
		if node.Alias != nil {
			return subscriptionYAMLValue(ctx, node.Alias, depth+1, budget)
		}
	}
	return nil, subscriptionContentError()
}

func sip008SubscriptionDocument(document map[string]any, raw any) (map[string]any, error) {
	version, ok := numberToInt64(document["version"])
	servers, array := raw.([]any)
	if !ok || version != 1 || !array || document["outbounds"] != nil || document["proxies"] != nil {
		return nil, subscriptionContentError()
	}
	outbounds := make([]any, 0, len(servers))
	seen := make(map[string]map[string]any)
	for _, entry := range servers {
		server := subscriptionObject(entry)
		id, valid := sip008SubscriptionID(server["id"])
		if !valid {
			outbounds = append(outbounds, nil)
			continue
		}
		if id != "" {
			if previous := seen[id]; previous != nil {
				if !reflect.DeepEqual(previous, server) {
					return nil, subscriptionContentError()
				}
				continue
			}
			seen[id] = server
		}
		if hasSubscriptionPlugin(server) || server["prefix"] != nil {
			outbounds = append(outbounds, nil)
			continue
		}
		definition := shadowsocksSubscriptionOutbound(server)
		if id != "" {
			sum := sha256.Sum256([]byte("sip008\x00" + id))
			outbounds = append(outbounds, sip008SubscriptionOutbound{definition, hex.EncodeToString(sum[:])})
		} else {
			outbounds = append(outbounds, definition)
		}
	}
	return map[string]any{"outbounds": outbounds}, nil
}

func shadowsocksSubscriptionOutbound(server map[string]any) map[string]any {
	return map[string]any{
		"protocol": "shadowsocks", "tag": subscriptionText(server["remarks"]),
		"settings": map[string]any{"address": server["server"], "port": server["server_port"], "method": server["method"], "password": server["password"]},
	}
}

type sip008SubscriptionOutbound struct {
	definition map[string]any
	identity   string
}

func sip008SubscriptionID(raw any) (string, bool) {
	switch typed := raw.(type) {
	case nil:
		return "", true
	case string:
		if utf8.RuneCountInString(typed) > 128 || strings.ContainsFunc(typed, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return "", false
		}
		return strings.TrimSpace(typed), true
	case json.Number:
		id := string(typed)
		digits := strings.TrimPrefix(id, "-")
		if len(digits) == 0 || len(id) > 128 || strings.ContainsFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) {
			return "", false
		}
		return id, true
	default:
		return "", false
	}
}

func hasSubscriptionPlugin(raw map[string]any) bool {
	for _, field := range []string{"plugin", "plugin_opts", "plugin-opts"} {
		if value := raw[field]; value != nil && value != "" {
			return true
		}
	}
	return false
}

func firstSubscriptionConfigLine(body []byte) string {
	for len(body) != 0 {
		line, rest, _ := bytes.Cut(body, []byte("\n"))
		line, _, _ = bytes.Cut(line, []byte("#"))
		if line = bytes.TrimSpace(line); len(line) != 0 {
			return string(line)
		}
		body = rest
	}
	return ""
}

func wireGuardSubscriptionDocument(body []byte) (map[string]any, error) {
	if len(body) > 64<<10 {
		return nil, subscriptionResourceError()
	}
	settings, peer := make(map[string]any), make(map[string]any)
	seen := make(map[string]bool)
	interfaceSeen, inPeer := false, false
	for _, row := range strings.Split(string(body), "\n") {
		row, _, _ = strings.Cut(row, "#")
		row = strings.TrimSpace(row)
		switch {
		case row == "":
			continue
		case strings.EqualFold(row, "[Interface]") && !interfaceSeen:
			interfaceSeen = true
			continue
		case strings.EqualFold(row, "[Peer]") && interfaceSeen && !inPeer:
			inPeer = true
			continue
		}
		key, value, found := strings.Cut(row, "=")
		key, value = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)
		if !interfaceSeen || !found || value == "" || seen[key] && key != "address" && key != "dns" && key != "allowedips" {
			return nil, proxySubscriptionLinkError()
		}
		seen[key] = true
		if inPeer {
			switch key {
			case "publickey":
				peer["publicKey"] = value
			case "presharedkey":
				peer["preSharedKey"] = value
			case "endpoint":
				peer["endpoint"] = value
			case "allowedips":
				if !addWireGuardSubscriptionAddresses(peer, "allowedIPs", value) {
					return nil, proxySubscriptionLinkError()
				}
			case "persistentkeepalive":
				if strings.EqualFold(value, "off") {
					value = "0"
				}
				seconds, err := strconv.ParseUint(value, 10, 16)
				if err != nil {
					return nil, proxySubscriptionLinkError()
				}
				peer["keepAlive"] = seconds
			default:
				return nil, proxySubscriptionLinkError()
			}
			continue
		}
		switch key {
		case "privatekey":
			settings["secretKey"] = value
		case "address":
			if !addWireGuardSubscriptionAddresses(settings, "address", value) {
				return nil, proxySubscriptionLinkError()
			}
		case "dns":
			if !addWireGuardSubscriptionAddresses(settings, "remoteDNS", value) {
				return nil, proxySubscriptionLinkError()
			}
		case "mtu":
			mtu, err := strconv.ParseUint(value, 10, 16)
			if err != nil || mtu == 0 {
				return nil, proxySubscriptionLinkError()
			}
			settings["mtu"] = mtu
		case "listenport":
			if value != "0" {
				return nil, proxySubscriptionLinkError()
			}
		default:
			return nil, proxySubscriptionLinkError()
		}
	}
	if settings["secretKey"] == nil || settings["address"] == nil || peer["publicKey"] == nil || peer["endpoint"] == nil || peer["allowedIPs"] == nil {
		return nil, proxySubscriptionLinkError()
	}
	settings["peers"] = []any{peer}
	return map[string]any{"protocol": "wireguard", "settings": settings}, nil
}

func addWireGuardSubscriptionAddresses(owner map[string]any, field, raw string) bool {
	values, _ := owner[field].([]string)
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		addr, ipErr := netip.ParseAddr(value)
		_, prefixErr := netip.ParsePrefix(value)
		validAddr := ipErr == nil && addr.Zone() == ""
		if field == "remoteDNS" && !validAddr || field == "address" && !validAddr && prefixErr != nil ||
			field == "allowedIPs" && prefixErr != nil {
			return false
		}
		values = append(values, value)
	}
	owner[field] = values
	return true
}

func decodeAmneziaSubscription(ctx context.Context, body []byte, maxBytes, budget int) ([]byte, error) {
	compressed, err := decodeSubscriptionBase64(string(body[len("vpn://"):]))
	if err != nil || len(compressed) < 5 {
		return nil, proxySubscriptionLinkError()
	}
	length := int64(binary.BigEndian.Uint32(compressed[:4]))
	if length < 1 || length > int64(maxBytes) {
		return nil, subscriptionResourceError()
	}
	stream := bytes.NewReader(compressed[4:])
	reader, err := zlib.NewReader(stream)
	if err != nil {
		return nil, proxySubscriptionLinkError()
	}
	plain, readErr := io.ReadAll(io.LimitReader(subscriptionContextReader{ctx: ctx, reader: reader}, length+1))
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || int64(len(plain)) != length || stream.Len() != 0 {
		return nil, proxySubscriptionLinkError()
	}
	value, err := decodeSubscriptionJSON(ctx, plain, budget)
	if err != nil {
		return nil, err
	}
	root := subscriptionObject(value)
	selected := subscriptionText(root["defaultContainer"])
	protocol := ""
	switch selected {
	case "amnezia-xray":
		protocol = "xray"
	case "amnezia-wireguard":
		protocol = "wireguard"
	default:
		return nil, proxySubscriptionLinkError()
	}
	var selectedConfig map[string]any
	for _, container := range objects(root["containers"]) {
		if container["container"] != selected {
			continue
		}
		if selectedConfig != nil || protocol == "wireguard" && (container["awg"] != nil || container["xray"] != nil) {
			return nil, proxySubscriptionLinkError()
		}
		selectedConfig = subscriptionObject(container[protocol])
		if selectedConfig == nil {
			return nil, proxySubscriptionLinkError()
		}
	}
	profile := subscriptionText(selectedConfig["last_config"])
	if profile == "" {
		return nil, proxySubscriptionLinkError()
	}
	if protocol == "wireguard" {
		return decodeAmneziaWireGuard(ctx, root, selectedConfig, profile, budget)
	}
	config, err := decodeSubscriptionJSON(ctx, normalizeSubscriptionJSONC(trimSubscriptionDocument([]byte(profile))), budget)
	if err != nil || subscriptionObject(config)["outbounds"] == nil {
		return nil, proxySubscriptionLinkError()
	}
	return []byte(profile), nil
}

func decodeAmneziaWireGuard(ctx context.Context, root, server map[string]any, profile string, budget int) ([]byte, error) {
	for key := range server {
		switch key {
		case "last_config", "port", "cascade_endpoint", "cascade_port", "transport_proto", "subnet_address", "subnet_mask", "subnet_cidr", "isThirdPartyConfig":
		default:
			return nil, proxySubscriptionLinkError()
		}
	}
	value, err := decodeSubscriptionJSON(ctx, []byte(profile), budget)
	if err != nil {
		return nil, err
	}
	client := subscriptionObject(value)
	for key := range client {
		switch key {
		case "config", "hostName", "port", "cascade_endpoint", "cascade_port", "client_ip", "client_priv_key", "client_pub_key", "server_pub_key", "psk_key", "clientId", "allowed_ips", "persistent_keep_alive", "mtu", "transport_proto":
		case "isObfuscationEnabled":
			if client[key] != false {
				return nil, proxySubscriptionLinkError()
			}
		default:
			return nil, proxySubscriptionLinkError()
		}
	}
	ini := subscriptionText(client["config"])
	if strings.Contains(ini, "$PRIMARY_DNS") || strings.Contains(ini, "$SECONDARY_DNS") {
		var ok bool
		ini, ok = expandAmneziaDNS(ini, root)
		if !ok {
			return nil, proxySubscriptionLinkError()
		}
	}
	native, err := wireGuardSubscriptionDocument([]byte(ini))
	if err != nil {
		return nil, err
	}
	settings := subscriptionObject(native["settings"])
	peer := objects(settings["peers"])[0]
	if !matchesAmneziaEndpoint(server, client, subscriptionText(peer["endpoint"])) {
		return nil, proxySubscriptionLinkError()
	}
	for field, expected := range map[string]any{
		"client_priv_key": settings["secretKey"], "server_pub_key": peer["publicKey"], "psk_key": peer["preSharedKey"],
	} {
		if raw, present := client[field]; present {
			text, ok := raw.(string)
			if !ok || strings.TrimSpace(text) != subscriptionText(expected) {
				return nil, proxySubscriptionLinkError()
			}
		}
	}
	if spec := client["allowed_ips"]; spec != nil {
		allowed, _ := peer["allowedIPs"].([]string)
		prefixes := make(map[netip.Prefix]bool, len(allowed))
		for _, address := range allowed {
			prefix, _ := netip.ParsePrefix(address)
			prefixes[prefix.Masked()] = true
		}
		for _, address := range strings.Split(subscriptionStructuredList(spec), ",") {
			prefix, err := netip.ParsePrefix(strings.TrimSpace(address))
			if err != nil || !prefixes[prefix.Masked()] {
				return nil, proxySubscriptionLinkError()
			}
			delete(prefixes, prefix.Masked())
		}
		if len(prefixes) != 0 {
			return nil, proxySubscriptionLinkError()
		}
	}
	for _, field := range []struct {
		source string
		target map[string]any
		key    string
	}{{"mtu", settings, "mtu"}, {"persistent_keep_alive", peer, "keepAlive"}} {
		if raw, present := client[field.source]; present {
			value := subscriptionScalarText(raw)
			if field.source == "persistent_keep_alive" && strings.EqualFold(value, "off") {
				value = "0"
			}
			number, err := strconv.ParseUint(value, 10, 16)
			if err != nil || field.source == "mtu" && number == 0 ||
				field.target[field.key] != nil && field.target[field.key] != number {
				return nil, proxySubscriptionLinkError()
			}
			field.target[field.key] = number
		}
	}
	native["tag"] = subscriptionText(root["description"])
	return canonicalJSON(native)
}

func matchesAmneziaEndpoint(server, client map[string]any, endpoint string) bool {
	host, portText, err := net.SplitHostPort(endpoint)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	if err != nil || portErr != nil || port == 0 {
		return false
	}
	matchHost := func(expected string) bool {
		expected = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(expected, "]"), "["), ".")
		if addr, err := netip.ParseAddr(expected); err == nil {
			actual, err := netip.ParseAddr(host)
			return err == nil && addr == actual
		}
		return strings.EqualFold(expected, strings.TrimSuffix(host, "."))
	}
	matchPort := func(expected string) bool {
		number, err := strconv.ParseUint(expected, 10, 16)
		return err == nil && number == port
	}
	var cascadeHost, cascadePort bool
	for _, entry := range []map[string]any{server, client} {
		if transport := subscriptionStructuredField(entry, "transport_proto"); transport != "" && !strings.EqualFold(transport, "udp") {
			return false
		}
		if expected := subscriptionStructuredField(entry, "cascade_endpoint"); expected != "" {
			if !matchHost(expected) {
				return false
			}
			cascadeHost = true
		}
		if expected := subscriptionStructuredField(entry, "cascade_port"); expected != "" {
			if !matchPort(expected) {
				return false
			}
			cascadePort = true
		}
	}
	return (cascadeHost || client["hostName"] == nil || matchHost(subscriptionStructuredField(client, "hostName"))) &&
		(cascadePort || client["port"] == nil || matchPort(subscriptionStructuredField(client, "port")))
}

func expandAmneziaDNS(ini string, root map[string]any) (string, bool) {
	lines := strings.Split(ini, "\n")
	for index, line := range lines {
		key, value, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "DNS") {
			continue
		}
		var resolved []string
		value, _, _ = strings.Cut(value, "#")
		for _, address := range strings.Split(value, ",") {
			address = strings.TrimSpace(address)
			switch address {
			case "$PRIMARY_DNS":
				address = subscriptionText(root["dns1"])
			case "$SECONDARY_DNS":
				address = subscriptionText(root["dns2"])
				if address == "" {
					continue
				}
			}
			ip, err := netip.ParseAddr(address)
			if err != nil || ip.Zone() != "" {
				return "", false
			}
			resolved = append(resolved, ip.String())
		}
		lines[index] = "DNS = " + strings.Join(resolved, ", ")
	}
	return strings.Join(lines, "\n"), true
}
