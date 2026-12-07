package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

type subscriptionHTTPExchangeKey struct{}

// Version 8 reparses catalogs that previously skipped Google Drive XDRIVE outbounds.
const subscriptionHTTPValidatorVersion = "subscription-http-v8"

// Persist the validator with its catalog generation only after a successful
// import. The key binds the URL and configuration without persisting the URL.
type subscriptionHTTPValidator struct {
	etag, key  string
	compatible bool
}

type subscriptionHTTPExchange struct {
	prior, accepted subscriptionHTTPValidator
	unchanged       bool
}

func validSubscriptionETag(value string) bool {
	if len(value) > 1024 {
		return false
	}
	value = strings.TrimPrefix(value, "W/")
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for i := 1; i < len(value)-1; i++ {
		if value[i] < '!' || value[i] > '~' || value[i] == '"' {
			return false
		}
	}
	return true
}

func (server *Server) previousSubscriptionHTTPValidator(subscription map[string]any, url string) (map[string]any, subscriptionHTTPValidator, error) {
	// Bump the prefix when the catalog must be reimported after a parser change.
	sum := sha256.Sum256([]byte(subscriptionHTTPValidatorVersion + "\x00" + mustSubscriptionSourceRevision(subscription) + "\x00" + url))
	validator := subscriptionHTTPValidator{key: hex.EncodeToString(sum[:])}
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		return nil, validator, err
	}
	entry := subscriptionObject(state[subscriptionInventoryKey(state, subscription)])
	stored := subscriptionObject(entry["http_validator"])
	if stored["key"] != validator.key || entry["source_revision"] != mustSubscriptionSourceRevision(subscription) {
		return nil, validator, nil
	}
	etag, _ := stored["etag"].(string)
	compatible, ok := stored["compatible"].(bool)
	ref, refErr := decodeSubscriptionCatalogRef(entry["catalog_ref"])
	if !ok || !validSubscriptionETag(etag) || refErr != nil || ref.Count == 0 {
		return nil, validator, nil
	}
	// A stale validator must not pin a generation whose files have disappeared.
	reader, err := subscriptioncatalog.Open(server.secrets.subscriptionCatalogRoot(), ref)
	if err != nil {
		return nil, validator, nil
	}
	_ = reader.Close()
	validator.etag, validator.compatible = etag, compatible
	return entry, validator, nil
}

func (server *Server) confirmUnchangedSubscription(ctx context.Context, subscription, prior map[string]any, headers http.Header, channel subscriptionRefreshChannel) (map[string]any, error) {
	base, err := server.subscriptionCatalogBase(subscription, false)
	if err != nil {
		return nil, subscriptionCommitError{err: err}
	}
	if !equalJSONObject(base.entry, prior) {
		return nil, errSubscriptionCommitBusy
	}
	ref, err := decodeSubscriptionCatalogRef(base.entry["catalog_ref"])
	if err != nil || ref.Count == 0 {
		return nil, subscriptionCommitError{err: errors.New("validated subscription catalog is unavailable")}
	}
	reader, release, err := server.secrets.catalogReaders.acquire(server.secrets.subscriptionCatalogRoot(), ref)
	if err != nil {
		return nil, subscriptionCommitError{err: err}
	}
	defer release()
	countries, cities, pending, err := subscriptionCatalogLocations(ctx, reader, subscription)
	if err != nil {
		return nil, subscriptionCommitError{err: err}
	}
	result, err := server.commitSubscriptionCatalog(ctx, subscription, subscriptionText(base.entry["fingerprint"]), ref, base, headers, channel, false)
	if err != nil {
		return nil, err
	}
	result["countries"], result["cities"], result["locations_pending"] = countries, cities, pending
	subscriptionWalkStats{}.addSkipDiagnostics(result)
	return result, nil
}
