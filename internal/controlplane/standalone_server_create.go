package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

var errStandaloneServerExists = errors.New("standalone server ID already exists")

type standaloneDraftValidation struct{ result configValidation }

func (standaloneDraftValidation) Error() string { return "invalid standalone server draft" }

func (server *Server) createStandaloneServer(response http.ResponseWriter, request *http.Request, actor string, item map[string]any) {
	raw, _ := item["server_link"].(string)
	delete(item, "server_link")
	id := subscriptionText(item["id"])
	link, err := standaloneServerURI(raw)
	if err != nil {
		server.subscriptionRefreshError(response, request, id, actor, err)
		return
	}
	server.createImportedSubscription(response, request, actor, item, []byte(link), "")
}

func (server *Server) createImportedSubscription(response http.ResponseWriter, request *http.Request, actor string, item map[string]any, body []byte, urlValue string) {
	id := subscriptionText(item["id"])
	if urlValue != "" {
		token, err := randomURLToken(16)
		if err != nil {
			server.internalStateError(response, request, err)
			return
		}
		item["url_secret_ref"] = "subscriptions/" + id + "-" + token + ".url"
	}
	subscription, pending, err := server.prepareEntitySecrets("subscriptions", item, true)
	if err != nil {
		server.writeErrorResponse(response, request, http.StatusUnprocessableEntity, "invalid_entity_secret", err.Error())
		return
	}
	budget := subscriptionCatalogImportTimeout
	if urlValue != "" {
		budget += subscriptionDownloadTimeout(subscription)
	}
	ctx, cancel := context.WithTimeout(request.Context(), budget)
	defer cancel()
	if !server.subscriptionMu.TryLock() {
		server.writeErrorResponse(response, request, http.StatusConflict, "state_mutation_in_progress", "Another subscription operation is still in progress.")
		return
	}
	defer server.subscriptionMu.Unlock()
	if !server.tryLockDraftConfiguration(response, request) {
		return
	}
	digest := sha256.Sum256(body)
	ctx = context.WithValue(ctx, newImportContextKey{}, &newSubscriptionImport{urlValue, pending})
	_, result, err := server.prepareStandaloneDraft(ctx, subscription, hex.EncodeToString(digest[:]))
	server.configMu.Unlock()
	if err == nil && result == nil {
		if urlValue != "" {
			result, err = server.fetchSubscriptionURL(ctx, ctx, subscription, urlValue, true)
		} else {
			limit, limitErr := subscriptionNodeLimit(subscription)
			if subscription["source_kind"] == "server" {
				limit = 1
			}
			if limitErr != nil {
				err = limitErr
			} else {
				result, err = server.importSubscriptionCatalog(ctx, subscription, body, nil, limit, subscriptionRefreshChannel{Kind: "file"}, true)
			}
		}
	}
	var invalid standaloneDraftValidation
	var commitFailure subscriptionCommitError
	var unconfirmed subscriptionCatalogPublicationUnconfirmed
	switch {
	case err == nil:
		if result["replayed"] != true {
			server.audit(request, actor, "subscriptions.create", "ok", map[string]any{"id": id, "nodes": result["nodes"]})
		}
		server.writeJSON(response, http.StatusOK, result)
	case errors.As(err, &invalid):
		server.writeValidationError(response, request, invalid.result)
	case errors.Is(err, errStandaloneServerExists):
		server.writeErrorResponse(response, request, http.StatusConflict, "already_exists", "Entity ID already exists.")
	case errors.Is(err, errSubscriptionCommitBusy):
		server.writeErrorResponse(response, request, http.StatusConflict, "state_mutation_in_progress", "Another configuration-changing operation is still in progress.")
	case errors.Is(err, subscriptioncatalog.ErrNoSpace):
		server.writeErrorResponse(response, request, http.StatusInsufficientStorage, "subscription_storage_full", "Not enough storage for the subscription catalog.")
	case errors.As(err, &unconfirmed):
		server.writeErrorResponse(response, request, http.StatusInternalServerError, "subscription_publication_unconfirmed", "Storage durability could not be confirmed. Retry the same import to check the result.")
	case errors.As(err, &commitFailure):
		server.internalStateError(response, request, commitFailure.err)
	default:
		server.subscriptionRefreshError(response, request, id, actor, err)
	}
}

// Called with the configuration lock. A retry of the same confirmed import
// returns the existing source, while a different link or settings conflict.
func (server *Server) prepareStandaloneDraft(ctx context.Context, subscription map[string]any, fingerprint string) (map[string]any, map[string]any, error) {
	draft, err := server.getDraft()
	if err != nil {
		return nil, nil, err
	}
	items := collectionArray(draft["subscriptions"])
	if index := findEntityIndex(items, subscriptionText(subscription["id"])); index >= 0 {
		current, _ := items[index].(map[string]any)
		compare := cloneJSONObject(subscription)
		input, _ := ctx.Value(newImportContextKey{}).(*newSubscriptionImport)
		remote := input != nil && input.url != ""
		if remote {
			compare["url_secret_ref"] = current["url_secret_ref"]
		} else {
			compare["file_source_id"] = current["file_source_id"]
		}
		if !equalJSONObject(current, compare) {
			return nil, nil, errStandaloneServerExists
		}
		if remote {
			saved, readErr := server.secrets.read(subscriptionText(current["url_secret_ref"]), true)
			if readErr != nil {
				return nil, nil, readErr
			}
			if saved != input.url {
				return nil, nil, errStandaloneServerExists
			}
		}
		state, err := server.repository.auxiliary("subscription-nodes")
		if err != nil {
			return nil, nil, err
		}
		entry, _ := state[subscriptionInventoryKey(state, current)].(map[string]any)
		ref, err := decodeSubscriptionCatalogRef(entry["catalog_ref"])
		if err != nil || ref.Count == 0 || !subscriptionInventoryMatchesSource(current, entry) || (!remote && entry["fingerprint"] != fingerprint) || (remote && entry["source_revision"] != mustSubscriptionSourceRevision(current)) {
			return nil, nil, errStandaloneServerExists
		}
		_, release, err := server.secrets.catalogReaders.acquire(server.secrets.subscriptionCatalogRoot(), ref)
		if err != nil {
			return nil, nil, err
		}
		release()
		if runtime.GOOS != "windows" {
			// A prior response may have been lost after rename but before the
			// directory sync succeeded. Confirm both file renames on replay.
			dir, err := os.Open(server.repository.root)
			if err == nil {
				err = dir.Sync()
				_ = dir.Close()
			}
			if err != nil {
				return nil, nil, subscriptionCatalogPublicationUnconfirmed{cause: err}
			}
		}
		revision, err := revisionFor(draft)
		return nil, standaloneCreateResult(current, revision, ref, true), err
	}
	draft["subscriptions"] = append(items, subscription)
	normalizeConfigCompatibility(draft)
	objectAt(draft, "system")["deployment_ready"] = false
	validation := validateCurrentConfig(draft)
	if !validation.Valid {
		return nil, nil, standaloneDraftValidation{result: validation}
	}
	return draft, nil, nil
}

func standaloneCreateResult(subscription map[string]any, revision string, ref subscriptioncatalog.Ref, replayed bool) map[string]any {
	return map[string]any{
		"item": redactValue(subscription, "", false), "revision": revision, "nodes": int(ref.Count), "replayed": replayed,
	}
}

func (server *Server) publishStandaloneDraft(draft, subscription, state, previous map[string]any, ref subscriptioncatalog.Ref) (map[string]any, error) {
	revision, err := server.repository.saveDraft(draft)
	if err == nil {
		return standaloneCreateResult(subscription, revision, ref, false), nil
	}
	// A rename can succeed even if the directory sync or cache update fails.
	// Keep the catalog whenever the new draft is visible or visibility is unknown.
	actual, readErr := readJSONObject(filepath.Join(server.repository.root, "draft.json"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) || equalJSONObject(actual, draft) {
		return nil, subscriptionCatalogPublicationUnconfirmed{cause: err}
	}
	key := standaloneInventoryKey(subscription)
	if previous == nil {
		delete(state, key)
	} else {
		state[key] = previous
	}
	// A failed cleanup only leaves an unreachable scoped pointer. Retention
	// will remove it without touching the previous source under the same ID.
	_ = server.repository.saveAuxiliary("subscription-nodes", state)
	return nil, err
}

// Retention owns the same locks as publication. Snapshots and backup receipts
// keep their own catalog refs when a source disappears from all live configs.
func (server *Server) pruneUnusedStandalonePointers(ctx context.Context) error {
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		return err
	}
	scoped := make(map[string]bool)
	for key := range state {
		if tail, ok := strings.CutPrefix(key, standaloneInventoryPrefix); ok && safeRevision(tail) {
			scoped[key] = true
		}
	}
	if len(scoped) == 0 {
		return nil
	}
	keep := func(config map[string]any) {
		for _, subscription := range objects(config["subscriptions"]) {
			delete(scoped, standaloneInventoryKey(subscription))
		}
	}
	draft, err := server.getDraft()
	if err != nil {
		return err
	}
	keep(draft)
	active, err := server.repository.activeRevision()
	if err != nil {
		return err
	}
	lkg, err := server.repository.lkgRevision()
	if err != nil {
		return err
	}
	metadata, err := server.repository.metadata()
	if err != nil {
		return err
	}
	for _, revision := range []string{active, lkg, subscriptionText(metadata["previous_revision"])} {
		if revision == "" {
			continue
		}
		config, err := server.repository.loadGeneration(revision)
		if err != nil {
			return err
		}
		keep(config)
	}
	if len(scoped) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for key := range scoped {
		delete(state, key)
	}
	return server.repository.saveAuxiliary("subscription-nodes", state)
}
