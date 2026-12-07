package runtimeconfig

import (
	"errors"
	"strconv"
	"strings"
)

var errHysteriaOutboundHop = errors.New("invalid Hysteria 2 outbound port list or hopping interval")

// NormalizeHysteriaOutboundPorts accepts the port-list dialects used in
// subscription links. A list is bounded by the number of written entries,
// without expanding ranges into individual ports.
func NormalizeHysteriaOutboundPorts(raw string) (ports string, first int, err error) {
	if raw == "" || len(raw) > 4096 {
		return "", 0, errHysteriaOutboundHop
	}
	parts := strings.Split(strings.ReplaceAll(raw, ":", "-"), ",")
	if len(parts) > 256 {
		return "", 0, errHysteriaOutboundHop
	}
	for i, part := range parts {
		start, end, ranged := strings.Cut(strings.TrimSpace(part), "-")
		low, err := strconv.ParseUint(start, 10, 16)
		if err != nil || low == 0 {
			return "", 0, errHysteriaOutboundHop
		}
		if i == 0 {
			first = int(low)
		}
		parts[i] = strconv.FormatUint(low, 10)
		if ranged {
			high, err := strconv.ParseUint(end, 10, 16)
			if err != nil || high < low {
				return "", 0, errHysteriaOutboundHop
			}
			if high != low {
				parts[i] += "-" + strconv.FormatUint(high, 10)
			}
		}
	}
	return strings.Join(parts, ","), first, nil
}

// HysteriaOutboundHopMask uses the same FinalMask transport as the exported
// XRoute client profile. A single port may be imported without a mask.
func HysteriaOutboundHopMask(ports, interval string) (map[string]any, error) {
	normalized, _, err := NormalizeHysteriaOutboundPorts(ports)
	if err != nil || !strings.ContainsAny(normalized, ",-") {
		return nil, errHysteriaOutboundHop
	}
	if interval == "" {
		interval = "30"
	}
	start, end, ranged := strings.Cut(interval, "-")
	minimum, err := strconv.ParseUint(start, 10, 31)
	if err != nil || minimum < 5 {
		return nil, errHysteriaOutboundHop
	}
	interval = strconv.FormatUint(minimum, 10)
	if ranged {
		maximum, err := strconv.ParseUint(end, 10, 31)
		if err != nil || maximum < minimum {
			return nil, errHysteriaOutboundHop
		}
		interval += "-" + strconv.FormatUint(maximum, 10)
	}
	return map[string]any{"type": "udphop", "settings": map[string]any{
		"mode": "intervalRemote", "remotePorts": normalized, "interval": interval,
	}}, nil
}
