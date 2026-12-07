package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

const (
	defaultSubscriptionBytes = 8 << 20
	// Network admission/download and local import have separate bounded budgets.
	// Keep response headroom for their sum and the atomic publication result.
	subscriptionCatalogImportTimeout   = 2 * time.Minute
	subscriptionRefreshResponseTimeout = 3 * time.Minute
)

func isSubscriptionRefreshRequest(request *http.Request) bool {
	if request.Method != http.MethodPost && request.Method != http.MethodPut {
		return false
	}
	path, sub := strings.CutPrefix(request.URL.Path, apiPrefix+"/subscriptions/")
	id, refresh := strings.CutSuffix(path, "/refresh")
	return sub && refresh && entityIDPattern.MatchString(id)
}

type subscriptionFetchFunc func(context.Context, string, int) ([]byte, http.Header, error)
type subscriptionProxyFetchFunc func(context.Context, string, string, int) ([]byte, http.Header, error)
type subscriptionExitSelector func(context.Context, map[string]any, string) error

type subscriptionRefreshChannel struct {
	Kind, Outbound, Label string
	validator             subscriptionHTTPValidator
	unchanged             bool
}

type subscriptionCommitError struct{ err error }

var errSubscriptionCommitBusy = errors.New("another configuration-changing operation is in progress")

func (failure subscriptionCommitError) Error() string { return failure.err.Error() }
func (failure subscriptionCommitError) Unwrap() error { return failure.err }

var blockedSubscriptionNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func newSubscriptionFetcher() subscriptionFetchFunc {
	dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil, ForceAttemptHTTP2: true, MaxIdleConns: 4, MaxIdleConnsPerHost: 2,
		MaxConnsPerHost: 2, MaxResponseHeaderBytes: 64 << 10,
		IdleConnTimeout: 60 * time.Second, TLSHandshakeTimeout: 8 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second, ExpectContinueTimeout: time.Second,
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errors.New("subscription destination is invalid")
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, errors.New("subscription destination cannot be resolved")
		}
		for _, candidate := range addresses {
			if !publicSubscriptionIP(candidate) {
				continue
			}
			connection, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
			if dialErr == nil {
				return connection, nil
			}
		}
		return nil, errors.New("subscription destination has no reachable public address")
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("subscription redirects are disabled")
		},
	}
	return func(ctx context.Context, value string, maxBytes int) ([]byte, http.Header, error) {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return nil, nil, &subscriptionParseError{code: "invalid_scheme", message: "Subscription URL must use HTTPS without embedded credentials."}
		}
		return fetchSubscriptionRepresentations(ctx, client, parsed.String(), "", maxBytes)
	}
}

func newSubscriptionProxyFetcher() subscriptionProxyFetchFunc {
	return func(ctx context.Context, value, proxyAddress string, maxBytes int) ([]byte, http.Header, error) {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return nil, nil, &subscriptionParseError{code: "invalid_scheme", message: "Subscription URL must use HTTPS without embedded credentials."}
		}
		resolved, err := resolvePublicSubscriptionIP(ctx, parsed.Hostname())
		if err != nil {
			return nil, nil, err
		}
		proxyURL, err := url.Parse(proxyAddress)
		if err != nil || proxyURL.Scheme != "http" || proxyURL.Hostname() != "127.0.0.1" {
			return nil, nil, &subscriptionParseError{code: "unavailable", message: "Local subscription proxy is invalid."}
		}
		port := parsed.Port()
		if port == "" {
			port = "443"
		}
		originalHost := parsed.Host
		requestURL := *parsed
		requestURL.Host = net.JoinHostPort(resolved.String(), port)
		transport := &http.Transport{
			Proxy: http.ProxyURL(proxyURL), ForceAttemptHTTP2: false, DisableKeepAlives: true,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, ServerName: parsed.Hostname()},
			TLSHandshakeTimeout: 8 * time.Second, ResponseHeaderTimeout: 12 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("subscription redirects are disabled")
		}}
		return fetchSubscriptionRepresentations(ctx, client, requestURL.String(), originalHost, maxBytes)
	}
}

// Prefer the native representation used by XRoute for OpenWrt. The retry
// shares the original deadline, transport, destination and redirect policy.
func fetchSubscriptionRepresentations(ctx context.Context, client *http.Client, target, originalHost string, maxBytes int) ([]byte, http.Header, error) {
	exchange, _ := ctx.Value(subscriptionHTTPExchangeKey{}).(*subscriptionHTTPExchange)
	for _, compatible := range []bool{false, true} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, nil, &subscriptionParseError{code: "invalid_scheme", message: "Subscription URL is invalid."}
		}
		if originalHost != "" {
			request.Host = originalHost
		}
		if compatible {
			request.Header.Set("Accept", "text/plain, application/octet-stream, */*")
			request.Header.Set("User-Agent", "sb-gateway-subscription/1")
		} else {
			request.Header.Set("Accept", "application/json, text/plain;q=0.9, application/yaml;q=0.8, application/octet-stream;q=0.7, */*;q=0.5")
			request.Header.Set("User-Agent", "XRoute/0.1 (Xray-core)")
		}
		if exchange != nil && exchange.prior.compatible == compatible && validSubscriptionETag(exchange.prior.etag) {
			request.Header.Set("If-None-Match", exchange.prior.etag)
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, nil, &subscriptionParseError{code: "unavailable", message: "Subscription provider is unavailable."}
		}
		if exchange != nil && response.StatusCode == http.StatusNotModified && request.Header.Get("If-None-Match") != "" {
			response.Body.Close()
			tags := response.Header.Values("ETag")
			if len(tags) > 1 || (len(tags) == 1 && (!validSubscriptionETag(tags[0]) ||
				strings.TrimPrefix(tags[0], "W/") != strings.TrimPrefix(exchange.prior.etag, "W/"))) {
				return nil, nil, subscriptionContentError()
			}
			exchange.accepted, exchange.unchanged = exchange.prior, true
			if len(tags) == 1 {
				exchange.accepted.etag = tags[0]
			}
			return nil, response.Header.Clone(), nil
		}
		declined := !compatible && providerDeclinedSubscriptionFormat(response)
		if declined {
			response.Body.Close()
			continue
		}
		body, headers, err := readSubscriptionResponse(response, maxBytes)
		response.Body.Close()
		if !compatible && err == nil && strings.HasPrefix(http.DetectContentType(body), "text/html;") {
			continue
		}
		if exchange != nil && err == nil {
			if tags := headers.Values("ETag"); len(tags) == 1 && validSubscriptionETag(tags[0]) {
				exchange.accepted = subscriptionHTTPValidator{etag: tags[0], key: exchange.prior.key, compatible: compatible}
			}
		}
		return body, headers, err
	}
	return nil, nil, subscriptionContentError()
}

func providerDeclinedSubscriptionFormat(response *http.Response) bool {
	switch response.StatusCode {
	case http.StatusNotAcceptable, http.StatusUnsupportedMediaType:
		return true
	case http.StatusUnprocessableEntity:
		const limit = 4096
		body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || len(body) > limit {
			return false
		}
		var envelope struct {
			Code  string          `json:"code"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &envelope) != nil {
			return false
		}
		if envelope.Code != "" {
			return envelope.Code == "invalid_content"
		}
		var detail struct {
			Code string `json:"code"`
		}
		var shorthand string
		return json.Unmarshal(envelope.Error, &detail) == nil && detail.Code == "invalid_content" ||
			json.Unmarshal(envelope.Error, &shorthand) == nil && shorthand == "invalid_content"
	default:
		return false
	}
}

func resolvePublicSubscriptionIP(ctx context.Context, hostname string) (netip.Addr, error) {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", hostname)
	if err != nil {
		return netip.Addr{}, &subscriptionParseError{code: "unavailable", message: "Subscription destination cannot be resolved."}
	}
	for _, address := range addresses {
		if publicSubscriptionIP(address) {
			return address.Unmap(), nil
		}
	}
	return netip.Addr{}, &subscriptionParseError{code: "non_public_destination", message: "Subscription destination is not public."}
}

func readSubscriptionResponse(response *http.Response, maxBytes int) ([]byte, http.Header, error) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, response.Header.Clone(), &subscriptionParseError{code: "upstream_http_" + strconv.Itoa(response.StatusCode), message: "Subscription provider rejected the request."}
	}
	if response.ContentLength > int64(maxBytes) {
		return nil, response.Header.Clone(), &subscriptionParseError{code: "too_large", message: "Subscription response exceeds the configured limit."}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, response.Header.Clone(), &subscriptionParseError{code: "unavailable", message: "Subscription response could not be read."}
	}
	if len(body) > maxBytes {
		return nil, response.Header.Clone(), &subscriptionParseError{code: "too_large", message: "Subscription response exceeds the configured limit."}
	}
	return body, response.Header.Clone(), nil
}

func publicSubscriptionIP(value netip.Addr) bool {
	value = value.Unmap()
	if !value.IsValid() || !value.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range blockedSubscriptionNetworks {
		if prefix.Contains(value) {
			return false
		}
	}
	return true
}

func (server *Server) refreshSubscription(response http.ResponseWriter, request *http.Request) {
	payload, ok := server.requireCSRF(response, request)
	if !ok {
		return
	}
	subscriptionID := request.PathValue("subscription")
	admissionStarted := time.Now()
	subscription, ok := server.draftEntity(response, request, "subscriptions", subscriptionID)
	if !ok {
		return
	}
	fileUpload := request.Method == http.MethodPut
	if fileUpload != subscriptionUsesLocalImport(subscription) ||
		fileUpload && request.Header.Get("X-XRoute-File-Source") != subscriptionText(subscription["file_source_id"]) {
		server.writeErrorResponse(response, request, http.StatusConflict, "subscription_source_changed", "Use the refresh action for this subscription source.")
		return
	}
	ctx, cancel := context.WithDeadline(request.Context(), admissionStarted.Add(subscriptionDownloadTimeout(subscription)))
	defer cancel()
	if err := server.subscriptionMu.LockContext(ctx); err != nil {
		server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "admission_cancelled"})
		server.writeErrorResponse(response, request, http.StatusConflict, "state_mutation_in_progress", "Subscription refresh could not start within its request budget. Prior nodes remain unchanged; retry after the current operation completes.")
		return
	}
	defer server.subscriptionMu.Unlock()
	current, ok := server.draftEntity(response, request, "subscriptions", subscriptionID)
	if !ok {
		return
	}
	if mustSubscriptionSettingsRevision(current) != mustSubscriptionSettingsRevision(subscription) {
		server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "source_changed"})
		server.writeErrorResponse(response, request, http.StatusConflict, "subscription_source_changed", "Subscription settings changed while refresh was waiting. Prior nodes remain unchanged; refresh the current subscription again.")
		return
	}
	guard := mustSubscriptionSettingsRevision(current)
	ctx = context.WithValue(ctx, subscriptionCatalogDraftGuardKey{}, guard)
	importParent := context.WithValue(request.Context(), subscriptionCatalogDraftGuardKey{}, guard)
	var result map[string]any
	var err error
	if fileUpload {
		body, ok := server.readSubscriptionUpload(response, request, current)
		if !ok {
			return
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		} else {
			importContext, stopImport := context.WithTimeout(importParent, subscriptionCatalogImportTimeout)
			defer stopImport()
			var maxNodes int
			maxNodes, err = subscriptionNodeLimit(current)
			if err == nil && current["source_kind"] == "server" {
				var link string
				link, err = standaloneServerURI(string(body))
				body = []byte(link)
				maxNodes = 1
			}
			if err == nil {
				result, err = server.importSubscriptionCatalog(importContext, current, body, nil, maxNodes, subscriptionRefreshChannel{Kind: "file"}, false)
			}
		}
	} else {
		result, err = server.refreshSubscriptionWithContexts(importParent, ctx, current)
	}
	if err != nil {
		var unconfirmed subscriptionCatalogPublicationUnconfirmed
		if errors.As(err, &unconfirmed) {
			server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "unconfirmed", map[string]any{"id": subscriptionID, "published": true})
			server.writeErrorResponse(response, request, http.StatusInternalServerError, "subscription_publication_unconfirmed", "The complete new catalog is visible, but storage durability was not confirmed. Reload its status before retrying.")
			return
		}
		if errors.Is(err, subscriptioncatalog.ErrNoSpace) {
			server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "storage_full"})
			server.writeErrorResponse(response, request, http.StatusInsufficientStorage, "subscription_storage_full", "Not enough storage for the subscription catalog. The previous catalog was preserved.")
			return
		}
		if errors.Is(err, errSubscriptionSourceChanged) {
			server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "source_changed"})
			server.writeErrorResponse(response, request, http.StatusConflict, "subscription_source_changed", "Subscription settings changed while refresh was waiting. Prior nodes remain unchanged; refresh the current subscription again.")
			return
		}
		if errors.Is(err, errSubscriptionCommitBusy) {
			server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "busy"})
			server.writeErrorResponse(response, request, http.StatusConflict, "state_mutation_in_progress", "Another configuration-changing operation is still in progress. Prior subscription nodes were preserved; retry after it completes.")
			return
		}
		var commitFailure subscriptionCommitError
		if errors.As(err, &commitFailure) {
			server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "rejected", map[string]any{"id": subscriptionID, "error_type": "state_commit"})
			server.internalStateError(response, request, commitFailure.err)
			return
		}
		server.subscriptionRefreshError(response, request, subscriptionID, fmt.Sprint(payload["sub"]), err)
		return
	}
	details := map[string]any{"id": subscriptionID, "fingerprint": result["fingerprint"]}
	copySubscriptionResultDiagnostics(details, result)
	server.audit(request, fmt.Sprint(payload["sub"]), "subscriptions.refresh", "ok", details)
	server.writeJSON(response, http.StatusOK, result)
}

func subscriptionDownloadTimeout(subscription map[string]any) time.Duration {
	return time.Duration(boundedSubscriptionInteger(subscription["download_timeout_seconds"], 30, 2, 30)) * time.Second
}

func (server *Server) refreshSubscriptionNow(parent context.Context, subscription map[string]any) (map[string]any, error) {
	return server.refreshSubscriptionWithContexts(parent, parent, subscription)
}

func (server *Server) refreshSubscriptionWithContexts(importParent, networkParent context.Context, subscription map[string]any) (map[string]any, error) {
	if err := importParent.Err(); err != nil {
		return nil, err
	}
	if err := networkParent.Err(); err != nil {
		return nil, err
	}
	reference, _ := subscription["url_secret_ref"].(string)
	value, err := server.secrets.read(strings.TrimSpace(reference), true)
	if err != nil {
		return nil, errors.New("subscription URL is not provisioned")
	}
	return server.fetchSubscriptionURL(importParent, networkParent, subscription, value, false)
}

func (server *Server) fetchSubscriptionURL(importParent, networkParent context.Context, subscription map[string]any, value string, creating bool) (map[string]any, error) {
	maxNodes, err := subscriptionNodeLimit(subscription)
	if err != nil {
		return nil, err
	}
	previous, validator, err := server.previousSubscriptionHTTPValidator(subscription, value)
	if err != nil {
		return nil, subscriptionCommitError{err: err}
	}
	if creating {
		previous = nil
		validator.etag = ""
	}
	maxBytes := boundedSubscriptionInteger(subscription["max_download_bytes"], defaultSubscriptionBytes, 1024, defaultSubscriptionBytes)
	ctx, cancel := context.WithTimeout(networkParent, subscriptionDownloadTimeout(subscription))
	defer cancel()
	var importContext context.Context
	channels, err := server.subscriptionRefreshChannels(subscription)
	if err != nil || len(channels) == 0 {
		if err == nil {
			err = &subscriptionParseError{code: "no_refresh_channel", message: "Subscription has no enabled refresh channel."}
		}
		return nil, err
	}
	var body []byte
	var headers http.Header
	for _, channel := range channels {
		if err = ctx.Err(); err != nil {
			break
		}
		exchange := subscriptionHTTPExchange{prior: validator}
		requestContext := context.WithValue(ctx, subscriptionHTTPExchangeKey{}, &exchange)
		if channel.Outbound == "direct-wan" {
			body, headers, err = server.fetchSubscription(requestContext, value, maxBytes)
		} else {
			if err = server.selectUpdateExit(ctx, subscription, channel.Outbound); err == nil {
				body, headers, err = server.fetchViaProxy(requestContext, value, "http://127.0.0.1:19080", maxBytes)
			}
		}
		if err == nil {
			if err = ctx.Err(); err != nil {
				break
			}
			if importContext == nil {
				var cancelImport context.CancelFunc
				importContext, cancelImport = context.WithTimeout(importParent, subscriptionCatalogImportTimeout)
				defer cancelImport()
			}
			channel.validator, channel.unchanged = exchange.accepted, exchange.unchanged
			if exchange.unchanged {
				return server.confirmUnchangedSubscription(importContext, subscription, previous, headers, channel)
			}
			result, importErr := server.importSubscriptionCatalog(importContext, subscription, body, headers, maxNodes, channel, creating)
			if importErr == nil {
				return result, nil
			}
			// A successful HTTP response can be an interstitial page. Preserve
			// channel fallback only for typed nonterminal provider parse errors;
			// local storage/identity/publication failures never refetch a body.
			var parsed *subscriptionParseError
			var local subscriptionCommitError
			if errors.As(importErr, &local) || !errors.As(importErr, &parsed) || terminalSubscriptionRefreshError(importErr) {
				return nil, importErr
			}
			err = importErr
			continue
		}
		if terminalSubscriptionRefreshError(err) {
			break
		}
	}
	if err == nil {
		err = &subscriptionParseError{code: "invalid_content", message: "Subscription contains no valid nodes."}
	}
	return nil, err
}

func subscriptionNodeLimit(subscription map[string]any) (int, error) {
	if value := subscription["max_nodes"]; value != nil {
		if limit, ok := jsonInteger(value); ok && limit > 0 {
			return limit, nil
		}
		return 0, &subscriptionParseError{code: "invalid_limit", message: "An explicit subscription node quota must be a positive integer."}
	}
	return 0, nil
}

const standaloneServerLinkMaxBytes = 64 << 10

func standaloneServerURI(raw string) (string, error) {
	link := strings.TrimSpace(raw)
	if len(raw) > standaloneServerLinkMaxBytes || strings.ContainsAny(link, "\r\n") || subscriptionLinkScheme(link) == "" {
		return "", proxySubscriptionLinkError()
	}
	return link, nil
}

func (server *Server) readSubscriptionUpload(response http.ResponseWriter, request *http.Request, subscription map[string]any) ([]byte, bool) {
	maxBytes := int64(boundedSubscriptionInteger(subscription["max_download_bytes"], defaultSubscriptionBytes, 1024, defaultSubscriptionBytes))
	if subscription["source_kind"] == "server" {
		maxBytes = min(maxBytes, standaloneServerLinkMaxBytes)
	}
	if request.ContentLength > maxBytes {
		server.writeErrorResponse(response, request, http.StatusRequestEntityTooLarge, "request_too_large", "Subscription file exceeds the configured size limit.")
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(response, request.Body, maxBytes))
	var sizeError *http.MaxBytesError
	switch {
	case errors.As(err, &sizeError):
		server.writeErrorResponse(response, request, http.StatusRequestEntityTooLarge, "request_too_large", "Subscription file exceeds the configured size limit.")
	case err != nil:
		server.writeErrorResponse(response, request, http.StatusBadRequest, "invalid_body", "Could not read the subscription file.")
	default:
		return body, true
	}
	return nil, false
}

func (server *Server) subscriptionRefreshError(response http.ResponseWriter, request *http.Request, id, actor string, err error) {
	code := subscriptionRefreshErrorCode(err)
	details := map[string]any{"id": id, "error_code": code}
	issue := map[string]any{"code": code}
	addSubscriptionFailureDiagnostics(details, err)
	addSubscriptionFailureDiagnostics(issue, err)
	server.audit(request, actor, "subscriptions.refresh", "rejected", details)
	requestID, _ := request.Context().Value(requestIDKey{}).(string)
	server.writeJSON(response, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{
		"code": "subscription_refresh_failed", "message": "Subscription download or validation failed. Prior nodes remain unchanged.",
		"details": []map[string]any{issue}, "request_id": requestID,
	}})
}

func subscriptionRefreshErrorCode(err error) string {
	var parsed *subscriptionParseError
	if errors.As(err, &parsed) {
		return parsed.code
	}
	return "invalid_content"
}

func (server *Server) commitSubscriptionNodes(subscription map[string]any, body []byte, headers http.Header, nodes []map[string]any, channel subscriptionRefreshChannel) (map[string]any, error) {
	// Download and parsing may run in the background, but publishing a new node
	// inventory is a state mutation. Do not wait while holding subscriptionMu:
	// a concurrent Apply/recovery owns mutationMu and must finish first.
	if !server.mutationMu.TryLock() {
		return nil, errSubscriptionCommitBusy
	}
	defer server.mutationMu.Unlock()
	if conflict, err := server.stateMutationConflict(mutationSubscription); err != nil {
		return nil, err
	} else if conflict != "" {
		return nil, errSubscriptionCommitBusy
	}
	server.configMu.Lock()
	defer server.configMu.Unlock()
	subscriptionID := fmt.Sprint(subscription["id"])
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		return nil, err
	}
	oldEntry, _ := state[subscriptionID].(map[string]any)
	previous := map[string]map[string]any{}
	endpointOldCounts := map[string]int{}
	logicalOldCounts := map[string]int{}
	for _, old := range objectNodes(oldEntry["nodes"]) {
		previous[stableSubscriptionIdentity(old)] = old
		endpointOldCounts[subscriptionEndpointIdentity(old)]++
		logicalOldCounts[subscriptionLogicalIdentity(old)]++
	}
	activeRevision, err := server.repository.activeRevision()
	if err != nil {
		return nil, err
	}
	var activeConfig map[string]any
	if activeRevision != "" {
		activeConfig, err = server.repository.loadGeneration(activeRevision)
		if err != nil {
			return nil, err
		}
	}
	// Prefer the applied identity during migration from position-based IDs.
	endpointAppliedCounts := map[string]int{}
	logicalAppliedCounts := map[string]int{}
	for _, old := range server.routerOSNodesForRevision(activeRevision, nil) {
		if subscriptionText(old["subscription_id"]) == subscriptionID && strings.HasPrefix(subscriptionText(old["id"]), subscriptionID+"-") {
			copy := cloneJSONObject(old)
			copy["id"] = strings.TrimPrefix(subscriptionText(old["id"]), subscriptionID+"-")
			previous[stableSubscriptionIdentity(copy)] = copy
			endpointAppliedCounts[subscriptionEndpointIdentity(copy)]++
			logicalAppliedCounts[subscriptionLogicalIdentity(copy)]++
		}
	}
	endpointPrevious := map[string][]map[string]any{}
	logicalPrevious := map[string][]map[string]any{}
	for _, old := range previous {
		endpointKey := subscriptionEndpointIdentity(old)
		endpointPrevious[endpointKey] = append(endpointPrevious[endpointKey], old)
		key := subscriptionLogicalIdentity(old)
		logicalPrevious[key] = append(logicalPrevious[key], old)
	}
	endpointCounts := map[string]int{}
	logicalCounts := map[string]int{}
	for _, node := range nodes {
		endpointCounts[subscriptionEndpointIdentity(node)]++
		logicalCounts[subscriptionLogicalIdentity(node)]++
	}
	usedIDs := map[string]bool{}
	fingerprintBytes := sha256.Sum256(body)
	fingerprint := hex.EncodeToString(fingerprintBytes[:])
	generation := fingerprint[:16]
	pending := make([]pendingEntitySecret, 0, len(nodes)*2)
	storedNodes := make([]any, 0, len(nodes))
	for _, source := range nodes {
		node := cloneJSONObject(source)
		identity := stableSubscriptionIdentity(node)
		node["stable_identity"], node["selection_identity"] = identity, identity
		old := previous[identity]
		if key := subscriptionEndpointIdentity(node); old == nil && endpointCounts[key] == 1 && endpointOldCounts[key] <= 1 && endpointAppliedCounts[key] <= 1 && len(endpointPrevious[key]) == 1 {
			old = endpointPrevious[key][0]
		}
		if key := subscriptionLogicalIdentity(node); old == nil && logicalCounts[key] == 1 && logicalOldCounts[key] <= 1 && logicalAppliedCounts[key] <= 1 && len(logicalPrevious[key]) == 1 {
			old = logicalPrevious[key][0]
		}
		if old != nil && !usedIDs[subscriptionText(old["id"])] {
			node["id"] = old["id"]
			node["selection_identity"] = stringDefault(old["selection_identity"], identity)
		}
		baseID := subscriptionText(node["id"])
		for suffix := 2; usedIDs[subscriptionText(node["id"])]; suffix++ {
			node["id"] = fmt.Sprintf("%s-%d", baseID, suffix)
		}
		usedIDs[subscriptionText(node["id"])] = true
		nodeID := fmt.Sprint(node["id"])
		if node["protocol"] == "hysteria2" {
			password := fmt.Sprint(node["_password"])
			delete(node, "_password")
			passwordRef := fmt.Sprintf("subscriptions/%s/generations/%s/%s.hysteria2-password", subscriptionID, generation, nodeID)
			pending = append(pending, pendingEntitySecret{reference: passwordRef, value: password, overwrite: true})
			node["password_secret_ref"] = passwordRef
			if obfsPassword, exists := node["_obfs_password"].(string); exists && obfsPassword != "" {
				delete(node, "_obfs_password")
				obfsRef := fmt.Sprintf("subscriptions/%s/generations/%s/%s.hysteria2-obfs-password", subscriptionID, generation, nodeID)
				pending = append(pending, pendingEntitySecret{reference: obfsRef, value: obfsPassword, overwrite: true})
				node["obfs_password_secret_ref"] = obfsRef
			}
		} else {
			uuid := fmt.Sprint(node["_uuid"])
			delete(node, "_uuid")
			uuidRef := fmt.Sprintf("subscriptions/%s/generations/%s/%s.uuid", subscriptionID, generation, nodeID)
			pending = append(pending, pendingEntitySecret{reference: uuidRef, value: uuid, overwrite: true})
			node["uuid_secret_ref"] = uuidRef
		}
		node["subscription_id"] = subscriptionID
		node["subscription_display_name"] = stringDefault(subscription["display_name"], subscriptionID)
		storedNodes = append(storedNodes, node)
	}
	if activeRevision != "" {
		snapshotName := "subscription-nodes-" + activeRevision
		snapshot, snapshotErr := server.repository.auxiliary(snapshotName)
		if snapshotErr != nil {
			return nil, snapshotErr
		}
		if len(snapshot) == 0 {
			activeNodes := runtimeSubscriptionNodes(activeConfig, state)
			values := make([]any, len(activeNodes))
			for index := range activeNodes {
				values[index] = cloneJSONObject(activeNodes[index])
			}
			if err := server.repository.saveAuxiliary(snapshotName, map[string]any{"revision": activeRevision, "nodes": values}); err != nil {
				return nil, err
			}
		}
	}
	undo, err := server.writeEntitySecrets(pending)
	if err != nil {
		return nil, err
	}
	provider := subscriptionProviderMetadata(headers)
	refreshedAt := server.now().UTC().Format(time.RFC3339Nano)
	state[subscriptionID] = map[string]any{
		"source_revision": mustSubscriptionSourceRevision(subscription),
		"subscription_id": subscriptionID, "fingerprint": fingerprint, "refreshed_at": refreshedAt,
		"nodes": storedNodes, "provider": provider,
		"update_channel": map[string]any{"kind": channel.Kind, "outbound": channel.Outbound, "label": channel.Label},
	}
	if err := server.repository.saveAuxiliary("subscription-nodes", state); err != nil {
		_ = undo()
		return nil, err
	}
	select {
	case server.subscriptionWake <- struct{}{}:
	default:
	}
	if err := server.pruneSubscriptionArtifacts(state); err != nil {
		log.Printf("subscription artifact retention deferred: %v", err)
	}
	countries, cities := subscriptionLocations(storedNodes)
	return map[string]any{
		"ok": true, "subscription_id": subscriptionID, "nodes": len(storedNodes),
		"countries": countries, "cities": cities, "locations_pending": countPendingLocations(storedNodes),
		"fingerprint": fingerprint, "provider": provider, "refreshed_at": refreshedAt,
		"update_channel": map[string]any{"kind": channel.Kind, "outbound": channel.Outbound, "label": channel.Label},
		"activated":      false, "message": subscriptionRefreshActivationMessage(activeConfig, subscription),
	}, nil
}

func subscriptionRefreshActivationMessage(activeConfig, refreshed map[string]any) string {
	for _, raw := range collectionArray(activeConfig["subscriptions"]) {
		applied, ok := raw.(map[string]any)
		if !ok || subscriptionText(applied["id"]) != subscriptionText(refreshed["id"]) {
			continue
		}
		if applied["enabled"] != false && mustSubscriptionSourceRevision(applied) == mustSubscriptionSourceRevision(refreshed) {
			return "Узлы загружены. Действующая подписка обновится в runtime автоматически."
		}
		return "Узлы загружены. Изменения подписки ожидают применения конфигурации."
	}
	return "Узлы загружены. Новая подписка начнёт работать после первого применения конфигурации."
}

func (server *Server) subscriptionRefreshChannels(subscription map[string]any) ([]subscriptionRefreshChannel, error) {
	result := make([]subscriptionRefreshChannel, 0, 12)
	seen := map[string]struct{}{}
	add := func(channel subscriptionRefreshChannel) {
		if len(result) >= 12 || channel.Outbound == "" {
			return
		}
		if _, exists := seen[channel.Outbound]; exists {
			return
		}
		seen[channel.Outbound] = struct{}{}
		result = append(result, channel)
	}
	if subscription["refresh_via_direct"] != false {
		add(subscriptionRefreshChannel{Kind: "direct", Outbound: "direct-wan", Label: "Прямой WAN"})
	}
	if subscription["refresh_via_vpn"] == false {
		return result, nil
	}
	activeRevision, err := server.repository.activeRevision()
	if err != nil || activeRevision == "" {
		return result, err
	}
	active, err := server.repository.loadGeneration(activeRevision)
	if err != nil {
		return nil, err
	}
	if subscription["refresh_via_active_outbounds"] != false {
		health, healthErr := server.repository.auxiliary("selector-health")
		if healthErr != nil {
			return nil, healthErr
		}
		candidateSet := map[string]struct{}{}
		for _, raw := range health {
			entry, _ := raw.(map[string]any)
			selected := subscriptionText(entry["selected"])
			if selected != "" && selected != "block" && selected != "direct-wan" {
				candidateSet[selected] = struct{}{}
			}
			availability, _ := entry["availability_ok"].(map[string]any)
			for candidate, available := range availability {
				if available == true && candidate != "block" && candidate != "direct-wan" {
					candidateSet[candidate] = struct{}{}
				}
			}
		}
		state, stateErr := server.repository.auxiliary("subscription-nodes")
		if stateErr != nil {
			return nil, stateErr
		}
		nodeSubscription := map[string]string{}
		nodeLabel := map[string]string{}
		for _, node := range runtimeSubscriptionNodes(active, state) {
			id := subscriptionText(node["id"])
			nodeSubscription[id] = subscriptionText(node["subscription_id"])
			nodeLabel[id] = stringDefault(node["label"], id)
		}
		keys := make([]string, 0, len(candidateSet))
		for candidate := range candidateSet {
			keys = append(keys, candidate)
		}
		currentID := subscriptionText(subscription["id"])
		sort.Slice(keys, func(left, right int) bool {
			leftOwn, rightOwn := nodeSubscription[keys[left]] == currentID, nodeSubscription[keys[right]] == currentID
			if leftOwn != rightOwn {
				return !leftOwn
			}
			return keys[left] < keys[right]
		})
		for _, candidate := range keys {
			add(subscriptionRefreshChannel{Kind: "active-vpn", Outbound: candidate, Label: stringDefault(nodeLabel[candidate], candidate)})
		}
	}
	if subscription["refresh_via_independent_reserves"] == true {
		for _, reserve := range collectionArray(active["subscription_reserves"]) {
			item, _ := reserve.(map[string]any)
			if item["enabled"] == false {
				continue
			}
			node, _ := item["node"].(map[string]any)
			add(subscriptionRefreshChannel{Kind: "independent-vless", Outbound: subscriptionText(node["id"]), Label: stringDefault(item["display_name"], subscriptionText(node["label"]))})
		}
	}
	return result, nil
}

func (server *Server) selectSubscriptionUpdateExit(ctx context.Context, _ map[string]any, outbound string) error {
	return selectSubscriptionXrayOutbound(ctx, server.opts.Runtime, outbound, runSubscriptionXrayCommand, server.repository, server.secrets.subscriptionCatalogRoot())
}

func terminalSubscriptionRefreshError(err error) bool {
	var parsed *subscriptionParseError
	if !errors.As(err, &parsed) {
		return false
	}
	if parsed.code == "invalid_scheme" || parsed.code == "non_public_destination" || parsed.code == "too_large" || parsed.code == "too_many_nodes" {
		return true
	}
	return parsed.code == "upstream_http_400" || parsed.code == "upstream_http_401" || parsed.code == "upstream_http_404"
}

func (server *Server) subscriptionNodes(response http.ResponseWriter, request *http.Request) {
	if _, ok := server.requireSession(response, request); !ok {
		return
	}
	subscription, ok := server.draftEntity(response, request, "subscriptions", request.PathValue("subscription"))
	if !ok {
		return
	}
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		server.internalStateError(response, request, err)
		return
	}
	entry, _ := state[subscriptionInventoryKey(state, subscription)].(map[string]any)
	if !subscriptionInventoryMatchesSource(subscription, entry) {
		entry = nil
	}
	if _, exists := entry["catalog_ref"]; exists {
		server.subscriptionCatalogNodes(response, request, subscription, entry)
		return
	}
	nodes := subscriptionNodeMetadata(subscription, collectionArray(entry["nodes"]))
	runtimeStatus, err := server.repository.auxiliary("subscription-runtime-status")
	if err != nil {
		server.internalStateError(response, request, err)
		return
	}
	_, cities := subscriptionLocations(nodes)
	server.writeJSON(response, http.StatusOK, map[string]any{
		"subscription_id": subscription["id"], "nodes": nodes, "cities": cities,
		"locations_pending": countPendingLocations(nodes), "provider": valueOrEmpty(entry["provider"]),
		"runtime_update": valueOrEmpty(runtimeStatus[fmt.Sprint(subscription["id"])]),
	})
}

func boundedSubscriptionInteger(value any, fallback, minimum, maximum int) int {
	parsed, ok := jsonInteger(value)
	if !ok {
		return fallback
	}
	if parsed < minimum {
		return minimum
	}
	if parsed > maximum {
		return maximum
	}
	return parsed
}

func subscriptionProviderMetadata(headers http.Header) map[string]any {
	result := map[string]any{}
	values := map[string]int64{}
	for _, field := range strings.Split(headers.Get("Subscription-Userinfo"), ";") {
		parts := strings.SplitN(strings.TrimSpace(field), "=", 2)
		if len(parts) != 2 {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err == nil && value >= 0 {
			values[strings.ToLower(strings.TrimSpace(parts[0]))] = value
		}
	}
	if expiry := values["expire"]; expiry > 0 {
		result["expires_at"] = time.Unix(expiry, 0).UTC().Format(time.RFC3339)
	}
	if total, exists := values["total"]; exists {
		upload, download := values["upload"], values["download"]
		used := upload + download
		remaining := total - used
		if remaining < 0 {
			remaining = 0
		}
		result["usage"] = map[string]any{"upload_bytes": upload, "download_bytes": download, "used_bytes": used, "total_bytes": total, "remaining_bytes": remaining}
	}
	return result
}

func subscriptionLocations(nodes []any) ([]string, []string) {
	countrySet, citySet := map[string]struct{}{}, map[string]struct{}{}
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		if country := subscriptionText(node["country"]); country != "" {
			countrySet[country] = struct{}{}
		}
		if city := subscriptionText(node["city"]); city != "" {
			citySet[city] = struct{}{}
		}
	}
	countries, cities := make([]string, 0, len(countrySet)), make([]string, 0, len(citySet))
	for value := range countrySet {
		countries = append(countries, value)
	}
	for value := range citySet {
		cities = append(cities, value)
	}
	sort.Strings(countries)
	sort.Slice(cities, func(left, right int) bool { return strings.ToLower(cities[left]) < strings.ToLower(cities[right]) })
	return countries, cities
}

func countPendingLocations(nodes []any) int {
	result := 0
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		if subscriptionText(node["city"]) == "" {
			result++
		}
	}
	return result
}

func subscriptionNodeMetadata(subscription map[string]any, values []any) []any {
	result := make([]any, 0, len(values))
	subscriptionID := fmt.Sprint(subscription["id"])
	for _, raw := range values {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		node = withSubscriptionLocationOverride(cloneJSONObject(node), subscription)
		protocol := subscriptionNodeProtocol(node)
		selectionKey, legacyKey, providerKey := subscriptionLocationKeys(subscriptionID, node)
		metadata := map[string]any{
			"id":                    scopedSubscriptionNodeID(subscriptionID, fmt.Sprint(node["id"])),
			"location_key":          selectionKey,
			"legacy_location_key":   legacyKey,
			"provider_location_key": providerKey, "label": node["label"], "country": node["country"],
			"city": node["city"], "city_source": stringDefault(node["city_source"], "unknown"),
			"transport": subscriptionTransport(node), "protocol": protocol, "subscription_id": subscriptionID,
			"subscription_display_name": stringDefault(subscription["display_name"], subscriptionID), "enabled": node["enabled"] != false,
		}
		if subscription["source_kind"] == "server" {
			metadata["source_type"] = "standalone-server"
		}
		if groups := collectionArray(node["provider_groups"]); len(groups) != 0 {
			metadata["provider_groups"] = groups
		}
		result = append(result, metadata)
	}
	return result
}

func runtimeSubscriptionNodes(config, state map[string]any) []map[string]any {
	result := make([]map[string]any, 0)
	for _, rawSubscription := range collectionArray(config["subscriptions"]) {
		subscription, ok := rawSubscription.(map[string]any)
		if !ok || subscription["enabled"] == false {
			continue
		}
		subscriptionID := subscriptionText(subscription["id"])
		entry, _ := state[subscriptionInventoryKey(state, subscription)].(map[string]any)
		if !subscriptionInventoryMatchesSource(subscription, entry) {
			continue
		}
		if reference, exists := entry["catalog_ref"]; exists {
			result = append(result, subscriptionCatalogNode(subscription, reference))
			continue
		}
		for _, rawNode := range collectionArray(entry["nodes"]) {
			node, ok := rawNode.(map[string]any)
			if !ok || node["enabled"] == false {
				continue
			}
			node = withSubscriptionLocationOverride(cloneJSONObject(node), subscription)
			providerKey := subscriptionText(node["location_key"])
			identity := stringDefault(node["selection_identity"], providerKey)
			protocol := subscriptionNodeProtocol(node)
			node["id"] = scopedSubscriptionNodeID(subscriptionID, subscriptionText(node["id"]))
			node["legacy_selection_key"] = scopedSubscriptionLocation(subscriptionID, providerKey, protocol)
			node["selection_key"] = scopedSubscriptionLocation(subscriptionID, identity, protocol)
			node["subscription_id"] = subscriptionID
			if subscription["source_kind"] == "server" {
				node["source_type"] = "standalone-server"
			}
			node["subscription_display_name"] = stringDefault(subscription["display_name"], subscriptionID)
			result = append(result, node)
		}
	}
	return result
}

func withSubscriptionLocationOverride(node, subscription map[string]any) map[string]any {
	overrides, _ := subscription["location_overrides"].(map[string]any)
	if len(overrides) == 0 {
		return node
	}
	id := subscriptionText(subscription["id"])
	selectionKey, legacyKey, providerKey := subscriptionLocationKeys(id, node)
	// Older configurations may have used the outbound protocol ("vless")
	// instead of the displayed one ("reality"), or an unscoped provider key.
	var oldProtocolKey string
	if providerKey != "" {
		oldProtocolKey = scopedSubscriptionLocation(id, providerKey, subscriptionText(node["protocol"]))
	}
	var override map[string]any
	for _, key := range []string{selectionKey, legacyKey, oldProtocolKey, providerKey} {
		if key != "" {
			override, _ = overrides[key].(map[string]any)
			if override != nil {
				break
			}
		}
	}
	if city := cleanSubscriptionLocation(subscriptionText(override["city"])); city != "" {
		node["city"], node["city_source"] = city, "manual"
	}
	if country := strings.ToUpper(subscriptionText(override["country"])); reserveCountryPattern.MatchString(country) {
		node["country"] = country
	}
	return node
}

func subscriptionLocationKeys(subscriptionID string, node map[string]any) (current, legacy, provider string) {
	protocol := subscriptionNodeProtocol(node)
	provider = subscriptionText(node["location_key"])
	if provider != "" {
		legacy = scopedSubscriptionLocation(subscriptionID, provider, protocol)
	}
	if key := subscriptionText(node["server_selection_key"]); key != "" {
		current = key
	} else if identity := subscriptionText(node["selection_identity"]); identity != "" {
		current = scopedSubscriptionLocation(subscriptionID, identity, protocol)
	} else {
		current = legacy
	}
	return current, legacy, provider
}

func subscriptionNodeProtocol(node map[string]any) string {
	protocol := stringDefault(node["protocol"], "vless")
	tls, _ := node["tls"].(map[string]any)
	reality, _ := tls["reality"].(map[string]any)
	if protocol == "vless" && reality != nil && reality["enabled"] != false {
		return "reality"
	}
	return protocol
}

func subscriptionTransport(node map[string]any) string {
	transport, _ := node["transport"].(map[string]any)
	return stringDefault(transport["type"], "tcp")
}

func scopedSubscriptionLocation(subscriptionID, location, protocol string) string {
	digest := sha256.Sum256([]byte(strings.ToLower(subscriptionID) + ":" + strings.ToLower(protocol) + ":" + strings.ToLower(location)))
	return hex.EncodeToString(digest[:])[:16]
}

func scopedSubscriptionNodeID(subscriptionID, nodeID string) string {
	combined := subscriptionID + "-" + nodeID
	if len(combined) <= 64 {
		return combined
	}
	digest := sha256.Sum256([]byte(combined))
	return strings.TrimRight(combined[:53], "-") + "-" + hex.EncodeToString(digest[:])[:10]
}

func subscriptionText(value any) string {
	text, _ := value.(string)
	return text
}
