package controlplane

import (
	"maps"
	"strings"
)

// An isolated, plain TCP Freedom fragment helper can be expressed on the
// caller's own connection. Keep other detours intact for admission to reject.
// Each profile owns its own tag namespace.
func foldSubscriptionFragmentHelpers(outbounds []any) error {
	tagIndex := make(map[string]int, len(outbounds))
	for index, raw := range outbounds {
		outbound := subscriptionObject(raw)
		if err := normalizeXrayObjectKeys(outbound, "tag", "protocol", "settings", "streamSettings", "proxySettings"); err != nil {
			return err
		}
		if tag := subscriptionText(outbound["tag"]); tag != "" {
			if _, duplicate := tagIndex[tag]; duplicate {
				tagIndex[tag] = -1
			} else {
				tagIndex[tag] = index
			}
		}
	}
	for index, raw := range outbounds {
		outbound := subscriptionObject(raw)
		if err := normalizeXrayOutboundKeys(outbound); err != nil {
			return err
		}
		stream := subscriptionObject(outbound["streamSettings"])
		switch strings.ToLower(firstNonEmpty(subscriptionText(stream["method"]), subscriptionText(stream["network"]))) {
		case "", "raw", "tcp":
		default:
			continue
		}
		if outbound["streamSettings"] != nil && stream == nil {
			continue
		}
		switch outbound["protocol"] {
		case "vless", "vmess", "trojan", "shadowsocks", "http", "socks":
		default:
			continue
		}
		if err := normalizeXrayObjectKeys(stream, "sockopt", "finalmask"); err != nil {
			return err
		}
		socket := subscriptionObject(stream["sockopt"])
		if stream["sockopt"] != nil && socket == nil {
			continue
		}
		if err := normalizeXrayObjectKeys(socket, "dialerProxy"); err != nil {
			return err
		}
		tag := subscriptionText(socket["dialerProxy"])
		if raw := outbound["proxySettings"]; raw != nil {
			link := subscriptionObject(raw)
			if err := normalizeXrayObjectKeys(link, "tag", "transportLayer"); err != nil {
				return err
			}
			if link["transportLayer"] != true || len(link) != 2 || len(socket) != 0 {
				continue
			}
			tag = subscriptionText(link["tag"])
		} else if len(socket) != 1 {
			continue
		}
		helperIndex, exists := tagIndex[tag]
		if !exists || helperIndex < 0 || helperIndex == index || stream["finalmask"] != nil {
			continue
		}
		mask := subscriptionFreedomFragment(subscriptionObject(outbounds[helperIndex]))
		if mask == nil {
			continue
		}
		if stream == nil {
			stream = make(map[string]any)
		}
		stream["finalmask"] = map[string]any{"tcp": []any{mask}}
		delete(stream, "sockopt")
		delete(outbound, "proxySettings")
		outbound["streamSettings"] = stream
	}
	return nil
}

func subscriptionFreedomFragment(outbound map[string]any) map[string]any {
	if outbound["protocol"] != "freedom" {
		return nil
	}
	for key := range outbound {
		switch key {
		case "tag", "protocol", "settings", "streamSettings":
		default:
			return nil
		}
	}
	if settings := subscriptionObject(outbound["settings"]); len(settings) == 1 && outbound["streamSettings"] == nil {
		fragment := subscriptionObject(settings["fragment"])
		if len(fragment) == 0 || fragment["length"] == nil {
			return nil
		}
		result := make(map[string]any, len(fragment))
		for key, value := range fragment {
			switch key {
			case "packets", "length", "maxSplit":
				result[key] = value
			case "interval":
				result["delay"] = value
			default:
				return nil
			}
		}
		return map[string]any{"type": "fragment", "settings": result}
	}
	if outbound["settings"] != nil && (subscriptionObject(outbound["settings"]) == nil || len(subscriptionObject(outbound["settings"])) != 0) {
		return nil
	}
	stream := subscriptionObject(outbound["streamSettings"])
	if len(stream) != 1 {
		return nil
	}
	mask := subscriptionObject(stream["finalmask"])
	items := objects(mask["tcp"])
	if len(mask) == 1 && len(items) == 1 && items[0]["type"] == "fragment" {
		return maps.Clone(items[0])
	}
	return nil
}
