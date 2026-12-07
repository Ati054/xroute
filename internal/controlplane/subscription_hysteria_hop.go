package controlplane

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/Ati054/xroute/internal/runtimeconfig"
)

// net/url accepts only a numeric authority port. Keep a written list before
// handing the rest to the ordinary URL parser, including bracketed IPv6.
func parseHysteriaSubscriptionURL(link string) (*url.URL, string, error) {
	scheme, rest, ok := strings.Cut(link, "://")
	if !ok {
		return nil, "", proxySubscriptionLinkError()
	}
	end := len(rest)
	if slash := strings.IndexAny(rest, "/?#"); slash >= 0 {
		end = slash
	}
	authority := rest[:end]
	var ports string
	hostStart := strings.LastIndexByte(authority, '@') + 1
	portSearch := hostStart
	if strings.HasPrefix(authority[hostStart:], "[") {
		if closeBracket := strings.IndexByte(authority[hostStart:], ']'); closeBracket >= 0 {
			portSearch += closeBracket + 1
		}
	}
	if colon := strings.IndexByte(authority[portSearch:], ':'); colon >= 0 {
		colon += portSearch
		if raw := authority[colon+1:]; strings.ContainsAny(raw, ",-:") {
			var first int
			var err error
			ports, first, err = runtimeconfig.NormalizeHysteriaOutboundPorts(raw)
			if err != nil {
				return nil, "", err
			}
			link = scheme + "://" + authority[:colon+1] + strconv.Itoa(first) + rest[end:]
		}
	}
	parsed, err := url.Parse(link)
	return parsed, ports, err
}

func subscriptionHysteriaHop(query url.Values, ports string) (int, map[string]any, error) {
	for _, key := range []string{"ports", "mport", "hop-interval"} {
		if len(query[key]) > 1 || len(query[key]) == 1 && query.Get(key) == "" {
			return 0, nil, proxySubscriptionLinkError()
		}
	}
	for _, key := range []string{"ports", "mport"} {
		if value := query.Get(key); value != "" {
			canonical, _, err := runtimeconfig.NormalizeHysteriaOutboundPorts(value)
			if err != nil || ports != "" && canonical != ports {
				return 0, nil, proxySubscriptionLinkError()
			}
			ports = canonical
		}
	}
	if ports == "" {
		if query.Has("hop-interval") {
			return 0, nil, proxySubscriptionLinkError()
		}
		return 0, nil, nil
	}
	_, first, err := runtimeconfig.NormalizeHysteriaOutboundPorts(ports)
	if err != nil {
		return 0, nil, proxySubscriptionLinkError()
	}
	if !strings.ContainsAny(ports, ",-") {
		return first, nil, nil
	}
	mask, err := runtimeconfig.HysteriaOutboundHopMask(ports, query.Get("hop-interval"))
	if err != nil {
		return 0, nil, proxySubscriptionLinkError()
	}
	settings := subscriptionObject(mask["settings"])
	return first, map[string]any{"remote_ports": settings["remotePorts"], "interval": settings["interval"]}, nil
}
