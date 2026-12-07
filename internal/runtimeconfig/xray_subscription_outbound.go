package runtimeconfig

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"regexp"
	"strings"
)

const MaxXraySubscriptionOutboundBytes = 64 << 10

var errXraySubscriptionOutbound = errors.New("unsupported native Xray subscription outbound")

var ErrXraySubscriptionDependency = errors.New("subscription outbound depends on another outbound")
var ErrXraySubscriptionTransport = errors.New("subscription outbound transport is unsupported")

func IsNativeSubscriptionProtocol(protocol string) bool {
	switch protocol {
	case "vless", "hysteria", "vmess", "trojan", "shadowsocks", "http", "socks", "wireguard", "masque":
		return true
	default:
		return false
	}
}

// CheckXraySubscriptionOutbound restricts provider JSON to standalone outbound
// definitions. Local resource access and references to other handlers belong
// to the gateway configuration.
func CheckXraySubscriptionOutbound(outbound map[string]any) error {
	protocol := textValue(outbound["protocol"])
	if !IsNativeSubscriptionProtocol(protocol) || len(objectValue(outbound["settings"])) == 0 {
		return errXraySubscriptionOutbound
	}
	for key := range outbound {
		switch key {
		case "tag", "protocol", "settings", "streamSettings", "mux", "targetStrategy":
		default:
			if strings.EqualFold(key, "proxySettings") {
				return ErrXraySubscriptionDependency
			}
			return errXraySubscriptionOutbound
		}
	}
	stream, ok := outbound["streamSettings"].(map[string]any)
	if !ok && outbound["streamSettings"] != nil {
		return errXraySubscriptionOutbound
	}
	for key, value := range stream {
		switch strings.ToLower(key) {
		case "sockopt":
			for field, item := range objectValue(value) {
				if strings.EqualFold(field, "dialerProxy") && item != "" {
					return ErrXraySubscriptionDependency
				}
			}
		case "address", "port":
			return errXraySubscriptionOutbound
		case "network", "method":
			if key != strings.ToLower(key) {
				return errXraySubscriptionOutbound
			}
		}
	}
	transport := strings.ToLower(textDefault(stream["method"], textValue(stream["network"])))
	if transport == "xdrive" {
		if !validSubscriptionXDrive(protocol, stream, objectValue(outbound["mux"])) {
			return ErrXraySubscriptionTransport
		}
		// Exempt only the validated top-level storage settings from the recursive ban.
		outbound = maps.Clone(outbound)
		stream = maps.Clone(stream)
		delete(stream, "xdriveSettings")
		outbound["streamSettings"] = stream
	} else if !IsNativeSubscriptionTransport(transport) {
		return ErrXraySubscriptionTransport
	}
	if !safeXraySubscriptionValues(outbound) {
		return errXraySubscriptionOutbound
	}
	return nil
}

var googleDriveFolderID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

func validSubscriptionXDrive(protocol string, stream, mux map[string]any) bool {
	if protocol != "vless" || !strings.EqualFold(textValue(stream["security"]), "tls") || mux["enabled"] != true {
		return false
	}
	for key := range stream {
		switch key {
		case "network", "method", "security", "tlsSettings", "xdriveSettings":
		default:
			return false
		}
	}
	if raw := stream["tlsSettings"]; raw != nil {
		tls, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range tls {
			switch key {
			case "serverName":
				switch textValue(value) {
				case "www.googleapis.com", "oauth2.googleapis.com", "www.google.com":
				default:
					return false
				}
			case "fingerprint", "alpn":
			default:
				return false
			}
		}
	}
	storage := objectValue(stream["xdriveSettings"])
	service := textValue(storage["service"])
	if len(storage) != 3 || (service != "google-drive" && service != "Google Drive") ||
		!googleDriveFolderID.MatchString(textValue(storage["remoteFolder"])) {
		return false
	}
	secrets, ok := storage["secrets"].([]any)
	if !ok || len(secrets) != 3 {
		return false
	}
	for _, value := range secrets {
		secret, ok := value.(string)
		if !ok || strings.TrimSpace(secret) == "" || len(secret) > 8192 || strings.ContainsAny(secret, "\r\n\x00") {
			return false
		}
	}
	return true
}

func IsNativeSubscriptionTransport(transport string) bool {
	switch strings.ToLower(transport) {
	case "", "tcp", "raw", "xhttp", "splithttp", "ws", "websocket", "grpc", "httpupgrade", "hysteria", "masque", "kcp", "mkcp":
		return true
	default:
		return false
	}
}

func safeXraySubscriptionValues(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			switch strings.ToLower(key) {
			case "dialerproxy":
				if item == "" {
					continue
				}
				return false
			case "allowinsecure":
				if item == false {
					continue
				}
				return false
			case "proxysettings", "certificatefile", "keyfile", "privatekeyfile", "publickeyfile",
				"masterkeylog", "script", "interface", "interfacedns", "mark", "tproxy",
				"customsockopt", "sendthrough", "reverse", "xdrivesettings":
				return false
			}
			if !safeXraySubscriptionValues(item) {
				return false
			}
		}
	case []any:
		for _, item := range typed {
			if !safeXraySubscriptionValues(item) {
				return false
			}
		}
	}
	return true
}

func readXraySubscriptionOutbound(reference, tag string, readSecret SecretReader) (map[string]any, error) {
	value, err := readSecret(reference)
	if err != nil || len(value) == 0 || len(value) > MaxXraySubscriptionOutboundBytes {
		return nil, errXraySubscriptionOutbound
	}
	parser := json.NewDecoder(strings.NewReader(value))
	parser.UseNumber()
	var outbound map[string]any
	if parser.Decode(&outbound) != nil || CheckXraySubscriptionOutbound(outbound) != nil {
		return nil, errXraySubscriptionOutbound
	}
	if _, err := parser.Token(); err != io.EOF {
		return nil, errXraySubscriptionOutbound
	}
	if outbound["protocol"] == "wireguard" {
		objectValue(outbound["settings"])["noKernelTun"] = true
	}
	outbound["tag"] = tag
	return outbound, nil
}
