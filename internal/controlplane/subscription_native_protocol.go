package controlplane

import (
	"encoding/base64"
	"encoding/hex"
	"net"
	"strconv"
	"strings"
)

type nativeSubscriptionAddress struct {
	host string
	port int64
}

func nativeSubscriptionEndpoint(protocol string, settings map[string]any) (nativeSubscriptionAddress, map[string]any, error) {
	if protocol == "wireguard" {
		peers := objects(settings["peers"])
		if len(peers) != 1 {
			return nativeSubscriptionAddress{}, nil, errInvalidXraySubscription
		}
		host, portText, err := net.SplitHostPort(subscriptionText(peers[0]["endpoint"]))
		port, portErr := strconv.ParseUint(portText, 10, 16)
		if err != nil || portErr != nil {
			return nativeSubscriptionAddress{}, nil, errInvalidXraySubscription
		}
		return nativeSubscriptionAddress{host, int64(port)}, peers[0], nil
	}
	endpoint, account := settings, settings
	if settings["vnext"] != nil || settings["servers"] != nil {
		field := "servers"
		if protocol == "vless" || protocol == "vmess" {
			field = "vnext"
		}
		servers := objects(settings[field])
		if len(servers) != 1 || settings["address"] != nil || settings["vnext"] != nil && settings["servers"] != nil {
			return nativeSubscriptionAddress{}, nil, errInvalidXraySubscription
		}
		endpoint, account = servers[0], servers[0]
		if endpoint["users"] != nil || field == "vnext" {
			users := objects(endpoint["users"])
			if len(users) != 1 {
				return nativeSubscriptionAddress{}, nil, errInvalidXraySubscription
			}
			account = users[0]
		}
	}
	port, ok := numberToInt64(endpoint["port"])
	if !ok {
		return nativeSubscriptionAddress{}, nil, errInvalidXraySubscription
	}
	return nativeSubscriptionAddress{subscriptionText(endpoint["address"]), port}, account, nil
}

func nativeSubscriptionCredentials(node map[string]any, protocol, transport string, settings, stream, account map[string]any) (func(), error) {
	var remove []struct {
		object map[string]any
		key    string
	}
	store := func(object map[string]any, key, credential string) string {
		value := subscriptionText(object[key])
		if value != "" {
			remove = append(remove, struct {
				object map[string]any
				key    string
			}{object, key})
			node[credential] = value
		}
		return value
	}
	switch protocol {
	case "vless", "vmess":
		id := store(account, "id", "_uuid")
		if id == "" || len(id) > 256 {
			return nil, errInvalidXraySubscription
		}
		if transport == "xdrive" {
			encryption := subscriptionText(account["encryption"])
			if encryption == "" || encryption == "none" || subscriptionText(account["flow"]) != "" {
				return nil, errInvalidXraySubscription
			}
		}
		if protocol == "vless" && account["encryption"] == nil {
			account["encryption"] = "none"
		}
	case "trojan", "shadowsocks":
		password := store(account, "password", "_password")
		if !validProxySubscriptionPassword(password) ||
			protocol == "shadowsocks" && !validShadowsocksSubscriptionMethod(subscriptionText(account["method"]), password) {
			return nil, errInvalidXraySubscription
		}
	case "http", "socks":
		user := store(account, "user", "_native_user")
		password := store(account, "pass", "_password")
		if (user == "" && password != "") || len(user) > 4096 || len(password) > 4096 ||
			strings.ContainsAny(user+password, "\r\n\x00") ||
			protocol == "socks" && (len(user) > 255 || len(password) > 255 || user != "" && password == "") {
			return nil, errInvalidXraySubscription
		}
	case "wireguard":
		privateKey := store(settings, "secretKey", "_password")
		preshared := store(account, "preSharedKey", "_obfs_password")
		if !validSubscriptionWireGuardKey(privateKey) || !validSubscriptionWireGuardKey(subscriptionText(account["publicKey"])) ||
			preshared != "" && !validSubscriptionWireGuardKey(preshared) {
			return nil, errInvalidXraySubscription
		}
		settings["noKernelTun"] = true
		node["transport"] = map[string]any{"type": "wireguard"}
	case "masque":
		if transport != "masque" || !strings.EqualFold(subscriptionText(stream["security"]), "tls") {
			return nil, errInvalidXraySubscription
		}
		config, _ := stream["masqueSettings"].(map[string]any)
		store(config, "user", "_native_user")
		store(config, "pass", "_password")
	case "hysteria":
		config, _ := stream["hysteriaSettings"].(map[string]any)
		version, valid := numberToInt64(settings["version"])
		if transport != "hysteria" || !valid || version != 2 || !strings.EqualFold(subscriptionText(stream["security"]), "tls") ||
			!validProxySubscriptionPassword(store(config, "auth", "_password")) {
			return nil, errInvalidXraySubscription
		}
		node["protocol"] = "hysteria2"
	}
	return func() {
		for _, field := range remove {
			delete(field.object, field.key)
		}
	}, nil
}

func validProxySubscriptionPassword(value string) bool {
	return value != "" && len(value) <= 4096 && !strings.ContainsAny(value, "\r\n\x00")
}

func validShadowsocksSubscriptionMethod(method, password string) bool {
	switch strings.ToLower(method) {
	case "aes-128-gcm", "aes-256-gcm", "chacha20-ietf-poly1305", "chacha20-poly1305",
		"xchacha20-ietf-poly1305", "xchacha20-poly1305":
		return true
	case "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305":
		size := 32
		if strings.EqualFold(method, "2022-blake3-aes-128-gcm") {
			size = 16
		}
		for _, key := range strings.Split(password, ":") {
			decoded, err := base64.StdEncoding.DecodeString(key)
			if err != nil || len(decoded) != size {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func validSubscriptionWireGuardKey(value string) bool {
	if len(value) == 64 {
		_, err := hex.DecodeString(value)
		return err == nil
	}
	data, err := decodeSubscriptionBase64(value)
	return err == nil && len(data) == 32
}
