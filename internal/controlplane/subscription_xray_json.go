package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Ati054/xroute/internal/memorybudget"
	"github.com/Ati054/xroute/internal/runtimeconfig"
)

var errInvalidXraySubscription = errors.New("invalid or ambiguous Xray subscription JSON")

var errInvalidXraySubscriptionReality = &subscriptionParseError{
	code: "invalid_xray_reality", message: "Xray subscription has an invalid REALITY public key or short ID.",
}
var errInvalidSubscriptionOutbound = &subscriptionParseError{
	code: "invalid_xray_outbound", message: "The bundled Xray rejected a subscription outbound.",
}

func (runtime *nativeRuntime) validateXraySubscriptionBatch(ctx context.Context, root string, outbounds []json.RawMessage) error {
	path := filepath.Join(root, "xray-import-check.json")
	body, err := json.Marshal(map[string]any{"outbounds": outbounds})
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return err
	}
	defer os.Remove(path)
	environment := []string{"XRAY_LOCATION_ASSET=" + runtime.options.RuleSetDir, fmt.Sprintf("GOMEMLIMIT=%d", memorybudget.Current().Worker)}
	err = runValidationCommandWithEnv(ctx, environment, runtime.options.XrayBinary, "run", "-test", "-config", path)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// Xray error output may include an endpoint or credential.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 23 {
			return errInvalidSubscriptionOutbound
		}
		return errors.New("Xray subscription validation did not complete")
	}
	return nil
}

func walkXrayJSONSubscription(ctx context.Context, body []byte, options subscriptionWalkOptions, emit func(map[string]any) error) (subscriptionWalkStats, error) {
	stats := subscriptionWalkStats{DecodedBytes: len(body)}
	if len(body) > options.MaxBytes {
		return stats, subscriptionResourceError()
	}
	if !utf8.Valid(body) {
		return stats, subscriptionContentError()
	}
	// Bound the decoded tree independently of the HTTP body. Small JSON keys
	// and values can otherwise expand substantially in memory.
	budget := min(256<<10, options.MaxIndexBytes/64)
	root, err := decodeStructuredSubscription(ctx, body, options.MaxBytes, budget)
	if err != nil {
		return stats, err
	}
	entries, ok := root.([]any)
	if !ok {
		entries = []any{root}
	}
	if err := foldSubscriptionFragmentHelpers(entries); err != nil {
		return stats, err
	}
	var nodes []map[string]any
	var definitionBytes int
	add := func(raw any, profileLabel string) error {
		entry := subscriptionObject(raw)
		sip, isSIP008 := raw.(sip008SubscriptionOutbound)
		if isSIP008 {
			entry = sip.definition
		}
		if entry["type"] != nil && entry["protocol"] == nil {
			if subscriptionProviderGroupMode(entry["type"]) != "" {
				return nil
			}
			stats.SupportedLines++
			if options.MaxNodes > 0 && stats.SupportedLines > options.MaxNodes {
				return tooManySubscriptionNodes()
			}
			node, err := structuredProxySubscriptionNode(entry)
			if err != nil {
				stats.skipNode(err)
				return nil
			}
			definitionBytes += len(subscriptionText(node["_native_xray"]))
			if definitionBytes > options.MaxBytes*2 {
				return subscriptionResourceError()
			}
			nodes = append(nodes, node)
			return nil
		}
		if err := normalizeXrayOutboundKeys(entry); err != nil {
			return err
		}
		protocol := subscriptionText(entry["protocol"])
		switch {
		case runtimeconfig.IsNativeSubscriptionProtocol(protocol):
		case protocol == "freedom" || protocol == "blackhole" || protocol == "dns" || protocol == "loopback":
			return nil
		default:
			stats.SkippedNodes++
			return nil
		}
		// Count expanded accounts as nodes so a provider cannot evade the
		// configured cap by putting them into a single vnext entry.
		definitions := xraySubscriptionDefinitions(entry)
		if len(definitions) == 0 {
			stats.SupportedLines++
			stats.SkippedNodes++
		}
		for _, definition := range definitions {
			if err := ctx.Err(); err != nil {
				return err
			}
			stats.SupportedLines++
			if options.MaxNodes > 0 && stats.SupportedLines > options.MaxNodes {
				break
			}
			node, err := xraySubscriptionNode(definition, profileLabel)
			if err != nil {
				stats.skipNode(err)
				continue
			}
			if isSIP008 {
				node["provider_server_identity"] = sip.identity
				setSubscriptionNodeID(node, 0)
			}
			definitionBytes += len(subscriptionText(node["_native_xray"]))
			if definitionBytes > options.MaxBytes*2 {
				return subscriptionResourceError()
			}
			nodes = append(nodes, node)
		}
		if options.MaxNodes > 0 && stats.SupportedLines > options.MaxNodes {
			return tooManySubscriptionNodes()
		}
		return nil
	}
	groupBudget := min(32768, options.MaxIndexBytes/192)
	groupNameCounts := make(map[string]int)
	for _, value := range entries {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		entry, _ := value.(map[string]any)
		firstNode := len(nodes)
		if err := normalizeXrayObjectKeys(entry, "outbounds", "endpoints", "remarks"); err != nil {
			return stats, err
		}
		list, leaves := entry["outbounds"].([]any)
		endpoints, hasEndpoints := entry["endpoints"].([]any)
		if leaves || hasEndpoints {
			list = append(list, endpoints...)
			if err := foldSubscriptionFragmentHelpers(list); err != nil {
				return stats, err
			}
			for _, outbound := range list {
				if err := add(outbound, subscriptionText(entry["remarks"])); err != nil {
					return stats, err
				}
			}
		} else if list, ok := entry["proxies"].([]any); ok {
			for _, outbound := range list {
				if err := add(outbound, ""); err != nil {
					return stats, err
				}
			}
		} else if entry["proxy-providers"] == nil {
			if err := add(entry, ""); err != nil {
				return stats, err
			}
		}
		topLevel := nodes[firstNode:]
		inline := make(map[string][]map[string]any)
		incomplete := make(map[string]bool)
		if err := walkInlineSubscriptionProviders(ctx, entry["proxy-providers"], func(provider string, outbound map[string]any) error {
			first := len(nodes)
			if err := add(outbound, ""); err != nil {
				return err
			}
			if len(nodes) == first {
				incomplete[provider] = true
			} else {
				inline[provider] = append(inline[provider], nodes[first:]...)
			}
			return nil
		}); err != nil {
			return stats, err
		}
		for provider := range incomplete {
			delete(inline, provider)
		}
		if err := attachSubscriptionProviderGroups(ctx, entry, topLevel, inline, groupNameCounts, &groupBudget); err != nil {
			return stats, err
		}
	}
	if len(nodes) == 0 {
		if stats.InvalidXrayReality != 0 {
			return stats, errInvalidXraySubscriptionReality
		}
		return stats, &subscriptionParseError{code: "unsupported_nodes", message: "Xray subscription contains no supported standalone outbounds."}
	}
	stats.ValidNodes = len(nodes)
	deduplicateSubscriptionNodeIDs(nodes)
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		discardAmbiguousProviderGroups(node, groupNameCounts)
		if err := emit(node); err != nil {
			return stats, err
		}
		stats.EmittedNodes++
	}
	return stats, nil
}

func tooManySubscriptionNodes() error {
	return &subscriptionParseError{code: "too_many_nodes", message: "Subscription contains too many nodes."}
}

// Xray's typed JSON decoder matches field names case-insensitively. Use the
// same spelling for fields read by the catalog, without rewriting arbitrary
// provider-owned maps such as HTTP headers or FinalMask settings.
func normalizeXrayObjectKeys(object map[string]any, fields ...string) error {
	for key, value := range object {
		for _, field := range fields {
			if key == field || !strings.EqualFold(key, field) {
				continue
			}
			if _, exists := object[field]; exists {
				return subscriptionContentError()
			}
			delete(object, key)
			object[field] = value
			break
		}
	}
	return nil
}

func normalizeXrayOutboundKeys(outbound map[string]any) error {
	if err := normalizeXrayObjectKeys(outbound, "tag", "protocol", "settings", "streamSettings", "mux", "targetStrategy"); err != nil {
		return err
	}
	settings, _ := outbound["settings"].(map[string]any)
	if err := normalizeXrayObjectKeys(settings, "address", "port", "id", "encryption", "version", "vnext", "servers", "peers", "secretKey", "noKernelTun", "user", "pass", "password", "method"); err != nil {
		return err
	}
	for _, field := range []string{"vnext", "servers"} {
		for _, server := range objects(settings[field]) {
			if err := normalizeXrayObjectKeys(server, "address", "port", "users", "method", "password"); err != nil {
				return err
			}
			for _, user := range objects(server["users"]) {
				if err := normalizeXrayObjectKeys(user, "id", "encryption", "user", "pass"); err != nil {
					return err
				}
			}
		}
	}
	for _, peer := range objects(settings["peers"]) {
		if err := normalizeXrayObjectKeys(peer, "endpoint", "publicKey", "preSharedKey"); err != nil {
			return err
		}
	}
	stream, _ := outbound["streamSettings"].(map[string]any)
	if err := normalizeXrayObjectKeys(stream, "network", "method", "security", "realitySettings", "hysteriaSettings", "xdriveSettings"); err != nil {
		return err
	}
	reality, _ := stream["realitySettings"].(map[string]any)
	if err := normalizeXrayObjectKeys(reality, "password", "publicKey", "shortId"); err != nil {
		return err
	}
	hysteria, _ := stream["hysteriaSettings"].(map[string]any)
	return normalizeXrayObjectKeys(hysteria, "auth")
}

func readXraySubscriptionJSON(ctx context.Context, decoder *json.Decoder, depth int, budget *int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > 64 || *budget <= 0 {
		return nil, errInvalidXraySubscription
	}
	*budget = *budget - 1
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		result := make(map[string]any)
		seen := make(map[string]bool)
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			fold := strings.ToLower(name)
			if err != nil || !ok || seen[fold] {
				return nil, errInvalidXraySubscription
			}
			seen[fold] = true
			item, err := readXraySubscriptionJSON(ctx, decoder, depth+1, budget)
			if err != nil {
				return nil, err
			}
			result[name] = item
		}
		if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
			return nil, errInvalidXraySubscription
		}
		return result, nil
	case json.Delim('['):
		var result []any
		for decoder.More() {
			item, err := readXraySubscriptionJSON(ctx, decoder, depth+1, budget)
			if err != nil {
				return nil, err
			}
			result = append(result, item)
		}
		if end, err := decoder.Token(); err != nil || end != json.Delim(']') {
			return nil, errInvalidXraySubscription
		}
		return result, nil
	default:
		return token, nil
	}
}

// Keep one endpoint/account per catalog record. This also handles legacy vnext
// arrays without letting Xray select a different endpoint from the one shown.
func xraySubscriptionDefinitions(entry map[string]any) []map[string]any {
	settings, _ := entry["settings"].(map[string]any)
	protocol := subscriptionText(entry["protocol"])
	field := "servers"
	if protocol == "vless" || protocol == "vmess" {
		field = "vnext"
	}
	if settings[field] == nil {
		return []map[string]any{entry}
	}
	if protocol == "hysteria" || protocol == "wireguard" || protocol == "masque" {
		return nil
	}
	if settings["address"] != nil || settings["id"] != nil {
		return nil
	}
	var definitions []map[string]any
	for _, server := range objects(settings[field]) {
		accounts := objects(server["users"])
		if server["users"] == nil && field == "servers" {
			accounts = []map[string]any{nil}
		}
		for _, account := range accounts {
			definition := maps.Clone(entry)
			options := maps.Clone(settings)
			endpoint := maps.Clone(server)
			if account != nil {
				endpoint["users"] = []any{account}
			}
			options[field] = []any{endpoint}
			definition["settings"] = options
			definitions = append(definitions, definition)
		}
	}
	return definitions
}

func xraySubscriptionNode(source map[string]any, profileLabel string) (map[string]any, error) {
	// The catalog owns tags. Keep no provider-owned selector or profile-wide
	// settings. Unknown executable fields are rejected by the shared guard.
	definition := cloneJSONObject(source)
	label := subscriptionText(definition["tag"])
	delete(definition, "tag")
	if err := runtimeconfig.CheckXraySubscriptionOutbound(definition); err != nil {
		return nil, err
	}
	settings, _ := definition["settings"].(map[string]any)
	stream, _ := definition["streamSettings"].(map[string]any)
	protocol := subscriptionText(definition["protocol"])
	endpoint, account, err := nativeSubscriptionEndpoint(protocol, settings)
	if err != nil {
		return nil, err
	}
	host, port := endpoint.host, endpoint.port
	if !validReserveHost(host) || port < 1 || port > 65535 {
		return nil, errInvalidXraySubscription
	}
	if label == "" || label == "proxy" {
		label = firstNonEmpty(profileLabel, host)
	}
	if cleanSubscriptionLocation(label) == "" || len(label) > 256 {
		label = host
	}
	transport := strings.ToLower(firstNonEmpty(subscriptionText(stream["method"]), subscriptionText(stream["network"]), "tcp"))
	switch transport {
	case "raw":
		transport = "tcp"
	case "splithttp":
		transport = "xhttp"
	case "websocket":
		transport = "ws"
	case "kcp":
		transport = "mkcp"
	}
	if transport == "xhttp" && !validXraySubscriptionDownload(stream, host) {
		return nil, errInvalidXraySubscription
	}
	if protocol == "vless" && transport == "hysteria" {
		return nil, errInvalidXraySubscription
	}
	node := map[string]any{
		"enabled": true, "label": label, "protocol": protocol, "server": host, "server_port": port,
		"transport": map[string]any{"type": transport},
	}
	switch strings.ToLower(subscriptionText(stream["security"])) {
	case "reality":
		if err := validateXraySubscriptionReality(subscriptionObject(stream["realitySettings"])); err != nil {
			return nil, err
		}
		node["tls"] = map[string]any{"reality": map[string]any{"enabled": true}}
	case "tls":
		node["tls"] = map[string]any{"enabled": true}
	case "", "none":
	default:
		return nil, errInvalidXraySubscription
	}
	removeCredentials, err := nativeSubscriptionCredentials(node, protocol, transport, settings, stream, account)
	if err != nil {
		return nil, err
	}
	data, err := canonicalJSON(definition)
	if err != nil || len(data) > runtimeconfig.MaxXraySubscriptionOutboundBytes {
		return nil, errInvalidXraySubscription
	}
	removeCredentials()
	if transport == "xdrive" {
		storage, _ := stream["xdriveSettings"].(map[string]any)
		delete(storage, "secrets")
		delete(account, "encryption")
	}
	variant, err := canonicalJSON(definition)
	if err != nil {
		return nil, errInvalidXraySubscription
	}
	fingerprint := sha256.Sum256(variant)
	node["native_xray_variant"] = hex.EncodeToString(fingerprint[:])
	node["_native_xray"] = string(data)
	endpointLabel := url.URL{Scheme: "xray", Host: net.JoinHostPort(host, strconv.FormatInt(port, 10)), Fragment: label}
	decorateSubscriptionNode(node, endpointLabel.String(), 0)
	return node, nil
}

// The XHTTP dialer expects a concrete XHTTP destination for the download leg.
// The routing catalog currently reserves only the primary endpoint's address.
func validXraySubscriptionDownload(stream map[string]any, host string) bool {
	if normalizeXrayObjectKeys(stream, "xhttpSettings", "splithttpSettings") != nil {
		return false
	}
	raw := stream["xhttpSettings"]
	if raw == nil {
		raw = stream["splithttpSettings"]
	}
	if raw == nil {
		return true
	}
	settings, ok := raw.(map[string]any)
	if !ok || normalizeXrayObjectKeys(settings, "extra", "downloadSettings") != nil {
		return false
	}
	// Xray's extra replaces the outer advanced settings, including the
	// download leg. The outer host, path and mode are retained by the core.
	if extra, present := settings["extra"]; present {
		if extra == nil {
			return true // A JSON null unmarshals to empty extra settings.
		}
		settings, ok = extra.(map[string]any)
		if !ok || normalizeXrayObjectKeys(settings, "downloadSettings") != nil {
			return false
		}
	}
	raw = settings["downloadSettings"]
	if raw == nil {
		return true
	}
	download, ok := raw.(map[string]any)
	if !ok || normalizeXrayObjectKeys(download, "address", "port", "method", "network") != nil {
		return false
	}
	method := download["network"]
	if download["method"] != nil {
		method = download["method"]
	}
	switch strings.ToLower(subscriptionText(method)) {
	case "splithttp", "xhttp":
	default:
		return false
	}
	port, valid := numberToInt64(download["port"])
	if !valid || port < 1 || port > 65535 {
		return false
	}
	address := subscriptionText(download["address"])
	if !validReserveHost(address) {
		return false
	}
	if strings.EqualFold(host, address) {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.Equal(net.ParseIP(address))
}

func validateXraySubscriptionReality(reality map[string]any) error {
	// Match the core alias precedence. An empty short ID is valid when the
	// server allows it. Truncated or malformed non-empty IDs are rejected.
	publicKey := firstNonEmpty(subscriptionText(reality["password"]), subscriptionText(reality["publicKey"]))
	key, err := base64.RawURLEncoding.DecodeString(publicKey)
	issue := subscriptionRealityFields{key: err != nil || len(key) != 32}
	if raw, present := reality["shortId"]; present {
		shortID, ok := raw.(string)
		_, err := hex.DecodeString(shortID)
		issue.shortID = !ok || len(shortID) > 16 || err != nil
	}
	if issue.key || issue.shortID {
		return issue
	}
	return nil
}
