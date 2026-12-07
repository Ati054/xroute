package controlplane

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"strings"
)

// Only an embedded ECHConfigList is portable across gateways. Inputs that
// require a DNS lookup or a file from the original client are rejected.
func structuredSubscriptionECH(clash, singBox any) (string, error) {
	if clash == nil && singBox == nil {
		return "", nil
	}
	if clash != nil && singBox != nil {
		return "", proxySubscriptionLinkError()
	}
	value, enabled := clash, "enable"
	if singBox != nil {
		value, enabled = singBox, "enabled"
	}
	options := subscriptionObject(value)
	if options == nil {
		return "", proxySubscriptionLinkError()
	}
	switch options[enabled] {
	case false:
		return "", nil
	case true:
	default:
		return "", proxySubscriptionLinkError()
	}
	for key := range options {
		if key != enabled && key != "config" {
			return "", proxySubscriptionLinkError()
		}
	}
	var data []byte
	if clash != nil {
		var err error
		data, err = base64.StdEncoding.DecodeString(subscriptionText(options["config"]))
		if err != nil {
			return "", proxySubscriptionLinkError()
		}
	} else {
		var text string
		switch config := options["config"].(type) {
		case string:
			text = config
		case []any:
			lines := make([]string, 0, len(config))
			for _, v := range config {
				line, ok := v.(string)
				if !ok {
					return "", proxySubscriptionLinkError()
				}
				lines = append(lines, line)
			}
			text = strings.Join(lines, "\n")
		}
		text = strings.TrimSpace(text)
		block, tail := pem.Decode([]byte(text))
		if !strings.HasPrefix(text, "-----BEGIN ECH CONFIGS-----") || block == nil || block.Type != "ECH CONFIGS" || len(bytes.TrimSpace(tail)) != 0 {
			return "", proxySubscriptionLinkError()
		}
		data = block.Bytes
	}
	if len(data) < 6 || int(binary.BigEndian.Uint16(data)) != len(data)-2 {
		return "", proxySubscriptionLinkError()
	}
	return base64.StdEncoding.EncodeToString(data), nil
}
