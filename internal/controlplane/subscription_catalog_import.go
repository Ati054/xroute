package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Ati054/xroute/internal/runtimeconfig"
	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

type subscriptionCatalogDraftGuardKey struct{}

var errSubscriptionSourceChanged = errors.New("subscription source changed during refresh")

type subscriptionCatalogPublicationUnconfirmed struct{ cause error }

func (failure subscriptionCatalogPublicationUnconfirmed) Error() string {
	return "complete subscription catalog is visible but durable publication is unconfirmed"
}
func (failure subscriptionCatalogPublicationUnconfirmed) Unwrap() error { return failure.cause }

// Imports are staged without mutation admission. Only the final source pointer
// replacement holds the configuration lock. Both the old and applied identity
// generations are checked again before publishing a completed new generation.
type subscriptionCatalogBase struct {
	entryKey         string
	entry            map[string]any
	entryRevision    string
	activeRevision   string
	metadataRevision string
	snapshotName     string
	snapshotRevision string
	activeConfig     map[string]any
	activeNodes      []map[string]any
	previousRows     []map[string]any
}

func (server *Server) subscriptionCatalogBase(subscription map[string]any, createStandalone bool) (subscriptionCatalogBase, error) {
	var result subscriptionCatalogBase
	id := subscriptionText(subscription["id"])
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		return result, err
	}
	result.entryKey = subscriptionInventoryKey(state, subscription)
	if createStandalone {
		result.entryKey = standaloneInventoryKey(subscription)
	}
	result.entry, _ = state[result.entryKey].(map[string]any)
	result.entryRevision, err = revisionFor(result.entry)
	if err != nil {
		return result, err
	}
	result.activeRevision, err = server.repository.activeRevision()
	if err != nil {
		return result, err
	}
	metadata, err := server.repository.metadata()
	if err != nil {
		return result, err
	}
	result.metadataRevision, err = revisionFor(metadata)
	if err != nil {
		return result, err
	}
	if result.activeRevision == "" {
		return result, nil
	}
	result.activeConfig, err = server.repository.loadGeneration(result.activeRevision)
	if err != nil {
		return result, err
	}
	snapshot := stringDefault(metadata["node_snapshot_revision"], result.activeRevision)
	if !safeRevision(snapshot) {
		return result, errors.New("invalid committed subscription snapshot")
	}
	result.snapshotName = "subscription-nodes-" + snapshot
	value, err := server.repository.auxiliary(result.snapshotName)
	if err != nil {
		return result, err
	}
	result.snapshotRevision, err = revisionFor(value)
	if err != nil {
		return result, err
	}
	if len(value) == 0 {
		result.activeNodes = runtimeSubscriptionNodes(result.activeConfig, state)
	} else if value["revision"] == snapshot {
		result.activeNodes = objectNodes(value["nodes"])
	} else {
		return result, errors.New("committed subscription snapshot mismatch")
	}
	for _, node := range result.activeNodes {
		if subscriptionText(node["subscription_id"]) == id {
			result.previousRows = append(result.previousRows, node)
		}
	}
	return result, nil
}

func (server *Server) catalogScratch() (string, func(), error) {
	root, err := server.secrets.path("subscription-catalogs")
	if err != nil {
		return "", nil, err
	}
	if err = os.MkdirAll(root, 0o700); err != nil {
		return "", nil, errors.New("subscription catalog storage is unavailable")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, errors.New("invalid subscription catalog storage")
	}
	path, err := os.MkdirTemp(root, ".prepare-")
	if err != nil {
		return "", nil, errors.New("subscription catalog staging is unavailable")
	}
	// path is allocated here, not derived from provider data or a manifest.
	return path, func() { _ = os.RemoveAll(path) }, nil
}

func subscriptionCatalogRecord(subscription, source map[string]any, secrets map[string]string, serverSelectionKey string) (subscriptioncatalog.Record, error) {
	var record subscriptioncatalog.Record
	node := cloneJSONObject(source)
	if secrets == nil {
		secrets = make(map[string]string)
		for _, field := range []struct{ input, output, marker string }{
			{"_uuid", "uuid_secret_ref", "@catalog:uuid"},
			{"_password", "password_secret_ref", "@catalog:password"},
			{"_obfs_password", "obfs_password_secret_ref", "@catalog:obfs-password"},
			{"_native_xray", "native_xray_secret_ref", "@catalog:native-xray"},
			{"_native_user", "native_user_secret_ref", "@catalog:native-user"},
		} {
			if value, ok := node[field.input].(string); ok && value != "" {
				secrets[field.marker] = value
				node[field.output] = field.marker
			}
			delete(node, field.input)
		}
	}
	id := subscriptionText(subscription["id"])
	identity := stableSubscriptionIdentity(node)
	node["stable_identity"] = identity
	if subscriptionText(node["selection_identity"]) == "" {
		node["selection_identity"] = identity
	}
	node["subscription_id"] = id
	node["subscription_display_name"] = stringDefault(subscription["display_name"], id)
	record.ID = scopedSubscriptionNodeID(id, subscriptionText(node["id"]))
	record.Stable = subscriptionCatalogIdentity(identity)
	record.Endpoint = subscriptionCatalogIdentity(subscriptionEndpointIdentity(node))
	record.Logical = subscriptionCatalogIdentity(subscriptionLogicalIdentity(node))
	fingerprint, err := subscriptionConnectionFingerprint(node, secrets)
	if err != nil {
		return record, err
	}
	metadata := map[string]any{
		"id": record.ID, "provider_node_id": node["id"], "subscription_id": id,
		"label": node["label"], "country": node["country"], "city": node["city"], "city_source": node["city_source"],
		"protocol": node["protocol"], "display_protocol": subscriptionNodeProtocol(node),
		"transport_type": subscriptionTransport(node), "transport": map[string]any{"type": subscriptionTransport(node)},
		"server": node["server"], "server_port": node["server_port"], "enabled": node["enabled"] != false,
		"location_key": node["location_key"], "selection_identity": node["selection_identity"],
		"selection_key":          scopedSubscriptionLocation(id, subscriptionText(node["selection_identity"]), subscriptionNodeProtocol(node)),
		"legacy_selection_key":   scopedSubscriptionLocation(id, subscriptionText(node["location_key"]), subscriptionNodeProtocol(node)),
		"definition_fingerprint": fingerprint,
	}
	if subscription["source_kind"] == "server" {
		key := stringDefault(serverSelectionKey, scopedSubscriptionLocation(id, subscriptionText(subscription["file_source_id"]), "server"))
		metadata["server_selection_key"], metadata["selection_key"] = key, key
	}
	if subscriptionNodeProtocol(node) == "reality" {
		metadata["tls"] = map[string]any{"reality": map[string]any{"enabled": true}}
	}
	if groups := subscriptionProviderGroupMetadata(id, node["_provider_groups"]); len(groups) != 0 {
		metadata["provider_groups"] = groups
	}
	record.Node, err = canonicalJSON(node)
	if err == nil {
		record.Secrets, err = canonicalJSON(secrets)
	}
	if err == nil {
		record.Metadata, err = canonicalJSON(metadata)
	}
	return record, err
}

type stagedSubscriptionNode struct {
	record   subscriptioncatalog.Record
	outbound json.RawMessage
	groups   []any
}

// Accept the batch in its original order, isolating rejected outbounds only
// when Xray actually validates the file and rejects its configuration.
func validateSubscriptionOutbounds(batch []stagedSubscriptionNode, validate func([]json.RawMessage) error) error {
	outbounds := make([]json.RawMessage, 0, len(batch))
	for _, entry := range batch {
		if len(entry.outbound) != 0 {
			outbounds = append(outbounds, entry.outbound)
		}
	}
	if len(outbounds) == 0 {
		return nil
	}
	return validate(outbounds)
}

func validateSubscriptionBatch(batch []stagedSubscriptionNode, remainingSplits *int, validate func([]json.RawMessage) error, accept func(stagedSubscriptionNode), reject func(stagedSubscriptionNode)) error {
	if err := validateSubscriptionOutbounds(batch, validate); err != nil {
		if !errors.Is(err, errInvalidSubscriptionOutbound) {
			return err
		}
		if len(batch) == 1 {
			reject(batch[0])
			return nil
		}
		if *remainingSplits <= 0 {
			return err
		}
		*remainingSplits -= 1
		middle := len(batch) / 2
		if err := validateSubscriptionBatch(batch[:middle], remainingSplits, validate, accept, reject); err != nil {
			return err
		}
		return validateSubscriptionBatch(batch[middle:], remainingSplits, validate, accept, reject)
	}
	for _, entry := range batch {
		accept(entry)
	}
	return nil
}

func (server *Server) buildRawSubscriptionCatalog(ctx context.Context, subscription map[string]any, body []byte, maxNodes int, root string, rejectedGroups map[string]bool) (subscriptioncatalog.Ref, subscriptionWalkStats, error) {
	builder, err := subscriptioncatalog.NewBuilder(root, subscriptioncatalog.DefaultLimits())
	if err != nil {
		return subscriptioncatalog.Ref{}, subscriptionWalkStats{}, err
	}
	defer builder.Abort()
	native, _ := server.runtime.(*nativeRuntime)
	batch := make([]stagedSubscriptionNode, 0, 32)
	remainingSplits, accepted, rejected := 128, 0, 0
	flush := func() error {
		validate := func(outbounds []json.RawMessage) error {
			return native.validateXraySubscriptionBatch(ctx, root, outbounds)
		}
		kept := make([]stagedSubscriptionNode, 0, len(batch))
		before := remainingSplits
		err := validateSubscriptionBatch(batch, &remainingSplits, validate, func(entry stagedSubscriptionNode) {
			kept = append(kept, entry)
		}, func(entry stagedSubscriptionNode) {
			rejected++
			for _, group := range entry.groups {
				rejectedGroups[subscriptionText(subscriptionObject(group)["name"])] = true
			}
		})
		if err != nil {
			return err
		}
		// Isolated checks alone cannot prove that the accepted definitions
		// still form a valid configuration together.
		if remainingSplits != before {
			if err := validateSubscriptionOutbounds(kept, validate); err != nil {
				return err
			}
		}
		for _, entry := range kept {
			if err := builder.Append(ctx, entry.record); err != nil {
				return err
			}
			accepted++
		}
		clear(batch)
		batch = batch[:0]
		return nil
	}
	stats, err := walkProxySubscription(ctx, body, subscriptionWalkOptions{MaxNodes: maxNodes, MaxBytes: defaultSubscriptionBytes, MaxLineBytes: 64 << 10, MaxIndexBytes: 64 << 20}, func(node map[string]any) error {
		record, err := subscriptionCatalogRecord(subscription, node, nil, "")
		if err != nil {
			return err
		}
		entry := stagedSubscriptionNode{record: record, groups: collectionArray(node["_provider_groups"])}
		if native != nil && node["_native_xray"] != nil {
			outbound, err := runtimeconfig.RenderCatalogOutbound(record)
			if err != nil {
				return err
			}
			entry.outbound = outbound
		}
		batch = append(batch, entry)
		if len(batch) == cap(batch) {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	stats.SkippedNodes += rejected
	if err != nil {
		return subscriptioncatalog.Ref{}, stats, err
	}
	if accepted == 0 && rejected > 0 {
		return subscriptioncatalog.Ref{}, stats, errInvalidSubscriptionOutbound
	}
	ref, err := builder.Seal(ctx)
	return ref, stats, err
}

// Legacy sources are bounded by the old import ceiling. New generations use
// the on-disk indexes directly, so migration does not reload their node maps.
func (server *Server) openPreviousSubscriptionCatalog(ctx context.Context, subscription map[string]any, entry map[string]any, rows []map[string]any, scoped bool, scratch string) (*subscriptioncatalog.Reader, func(), error) {
	if reference, exists := entry["catalog_ref"]; exists {
		ref, err := decodeSubscriptionCatalogRef(reference)
		if err != nil {
			return nil, nil, err
		}
		return server.secrets.catalogReaders.acquire(server.secrets.subscriptionCatalogRoot(), ref)
	}
	if scoped {
		for _, row := range rows {
			if reference, exists := row[subscriptionCatalogSentinel]; exists {
				ref, err := decodeSubscriptionCatalogRef(reference)
				if err != nil {
					return nil, nil, err
				}
				return server.secrets.catalogReaders.acquire(server.secrets.subscriptionCatalogRoot(), ref)
			}
		}
	} else {
		rows = objectNodes(entry["nodes"])
	}
	if len(rows) == 0 {
		return nil, func() {}, nil
	}
	path, err := os.MkdirTemp(scratch, "legacy-")
	if err != nil {
		return nil, nil, errors.New("subscription migration staging is unavailable")
	}
	builder, err := subscriptioncatalog.NewBuilder(path, subscriptioncatalog.DefaultLimits())
	if err != nil {
		return nil, nil, err
	}
	defer builder.Abort()
	for _, original := range rows {
		node := cloneJSONObject(original)
		if subscriptionText(node["selection_identity"]) == "" && subscriptionText(node["location_key"]) != "" {
			node["selection_identity"] = node["location_key"]
		}
		if scoped {
			baseID, err := previousSubscriptionBaseID(subscriptionText(subscription["id"]), node)
			if err != nil {
				return nil, nil, err
			}
			node["id"] = baseID
		}
		record, err := subscriptionCatalogRecord(subscription, node, map[string]string{}, "")
		if err != nil {
			return nil, nil, err
		}
		if err = builder.Append(ctx, record); err != nil {
			return nil, nil, err
		}
	}
	ref, err := builder.Seal(ctx)
	if err != nil {
		return nil, nil, err
	}
	reader, err := subscriptioncatalog.Open(path, ref)
	if err != nil {
		return nil, nil, err
	}
	return reader, func() { _ = reader.Close() }, nil
}

// Scoped IDs may be hash-shortened. Recover a legacy base only from a checked
// original secret reference or a reversible scope; never guess an inverse hash.
func previousSubscriptionBaseID(sourceID string, node map[string]any) (string, error) {
	runtimeID := subscriptionText(node["id"])
	if base := subscriptionText(node["provider_node_id"]); base != "" && scopedSubscriptionNodeID(sourceID, base) == runtimeID {
		return base, nil
	}
	for _, field := range []string{"uuid_secret_ref", "password_secret_ref", "obfs_password_secret_ref"} {
		parts := strings.Split(subscriptionText(node[field]), "/")
		if len(parts) != 5 || parts[0] != "subscriptions" || parts[1] != sourceID || parts[2] != "generations" || !subscriptionGenerationName.MatchString(parts[3]) {
			continue
		}
		for _, suffix := range []string{".uuid", ".hysteria2-password", ".hysteria2-obfs-password"} {
			if strings.HasSuffix(parts[4], suffix) {
				base := strings.TrimSuffix(parts[4], suffix)
				if scopedSubscriptionNodeID(sourceID, base) == runtimeID {
					return base, nil
				}
			}
		}
	}
	if strings.HasPrefix(runtimeID, sourceID+"-") {
		base := strings.TrimPrefix(runtimeID, sourceID+"-")
		if scopedSubscriptionNodeID(sourceID, base) == runtimeID {
			return base, nil
		}
	}
	return "", errors.New("legacy subscription identity cannot be safely recovered")
}

type subscriptionIdentityLookup interface {
	LookupUnique(context.Context, subscriptioncatalog.Kind, subscriptioncatalog.Key) (subscriptioncatalog.Record, error)
}

func subscriptionBulkIdentityLookup(reader *subscriptioncatalog.Reader) (subscriptionIdentityLookup, func(), error) {
	if reader == nil {
		return nil, func() {}, nil
	}
	session, err := reader.NewBulkLookupSession()
	if err != nil {
		return nil, nil, err
	}
	return session, func() { _ = session.Close() }, nil
}

func previousSubscriptionIdentity(ctx context.Context, old, applied subscriptionIdentityLookup, kind subscriptioncatalog.Kind, key subscriptioncatalog.Key) (map[string]any, error) {
	var selected subscriptioncatalog.Record
	found := false
	for _, reader := range []subscriptionIdentityLookup{old, applied} {
		if reader == nil {
			continue
		}
		record, err := reader.LookupUnique(ctx, kind, key)
		if errors.Is(err, subscriptioncatalog.ErrNotFound) {
			continue
		}
		if errors.Is(err, subscriptioncatalog.ErrAmbiguous) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if found && kind != subscriptioncatalog.Stable && selected.Stable != record.Stable {
			return nil, nil
		}
		selected, found = record, true
	}
	if !found {
		return nil, nil
	}
	var result map[string]any
	if json.Unmarshal(selected.Node, &result) != nil || result == nil {
		return nil, errors.New("invalid previous subscription identity")
	}
	return result, nil
}

func previousServerSelectionKey(ctx context.Context, readers ...*subscriptioncatalog.Reader) (string, error) {
	for _, reader := range readers {
		if reader == nil {
			continue
		}
		var key string
		if err := reader.WalkMetadata(ctx, func(row subscriptioncatalog.MetadataRecord) error {
			var metadata map[string]any
			if key != "" || json.Unmarshal(row.Data, &metadata) != nil {
				return errors.New("invalid standalone server catalog metadata")
			}
			key = subscriptionText(metadata["selection_key"])
			if decoded, err := hex.DecodeString(key); err != nil || len(decoded) != 8 {
				return errors.New("invalid standalone server selection key")
			}
			return nil
		}); err != nil || key != "" {
			return key, err
		}
	}
	return "", nil
}

func (server *Server) reconcileSubscriptionCatalog(ctx context.Context, subscription map[string]any, raw *subscriptioncatalog.Reader, old, applied *subscriptioncatalog.Reader, rejectedGroups map[string]bool) (subscriptioncatalog.Ref, error) {
	var serverSelectionKey string
	if subscription["source_kind"] == "server" {
		var err error
		serverSelectionKey, err = previousServerSelectionKey(ctx, old, applied)
		if err != nil {
			return subscriptioncatalog.Ref{}, err
		}
	}
	oldLookup, closeOldLookup, err := subscriptionBulkIdentityLookup(old)
	if err != nil {
		return subscriptioncatalog.Ref{}, err
	}
	defer closeOldLookup()
	appliedLookup, closeAppliedLookup, err := subscriptionBulkIdentityLookup(applied)
	if err != nil {
		return subscriptioncatalog.Ref{}, err
	}
	defer closeAppliedLookup()
	builder, err := subscriptioncatalog.NewBuilder(server.secrets.subscriptionCatalogRoot(), subscriptioncatalog.DefaultLimits())
	if err != nil {
		return subscriptioncatalog.Ref{}, err
	}
	defer builder.Abort()
	used := make(map[[32]byte]struct{})
	err = raw.Walk(ctx, func(record subscriptioncatalog.Record) error {
		var node map[string]any
		var secrets map[string]string
		if json.Unmarshal(record.Node, &node) != nil || json.Unmarshal(record.Secrets, &secrets) != nil {
			return errors.New("invalid staged subscription node")
		}
		if groups := collectionArray(node["_provider_groups"]); len(rejectedGroups) != 0 && len(groups) != 0 {
			node["_provider_groups"] = slices.DeleteFunc(groups, func(group any) bool {
				return rejectedGroups[subscriptionText(subscriptionObject(group)["name"])]
			})
		}
		previous, err := previousSubscriptionIdentity(ctx, oldLookup, appliedLookup, subscriptioncatalog.Stable, record.Stable)
		if err != nil {
			return err
		}
		for _, match := range []struct {
			kind subscriptioncatalog.Kind
			key  subscriptioncatalog.Key
		}{{subscriptioncatalog.Endpoint, record.Endpoint}, {subscriptioncatalog.Logical, record.Logical}} {
			if previous != nil {
				break
			}
			uniqueErr := raw.CheckUnique(ctx, match.kind, match.key)
			if errors.Is(uniqueErr, subscriptioncatalog.ErrAmbiguous) {
				continue
			}
			if uniqueErr != nil {
				return uniqueErr
			}
			previous, err = previousSubscriptionIdentity(ctx, oldLookup, appliedLookup, match.kind, match.key)
			if err != nil {
				return err
			}
		}
		identity := subscriptionText(node["stable_identity"])
		if previous != nil {
			if _, exists := used[sha256.Sum256([]byte(subscriptionText(previous["id"])))]; !exists {
				node["id"] = previous["id"]
				node["selection_identity"] = stringDefault(previous["selection_identity"], identity)
			}
		}
		base := subscriptionText(node["id"])
		for suffix := 2; ; suffix++ {
			key := sha256.Sum256([]byte(subscriptionText(node["id"])))
			if _, exists := used[key]; !exists {
				used[key] = struct{}{}
				break
			}
			node["id"] = fmt.Sprintf("%s-%d", base, suffix)
		}
		final, err := subscriptionCatalogRecord(subscription, node, secrets, serverSelectionKey)
		if err != nil {
			return err
		}
		return builder.Append(ctx, final)
	})
	if err != nil {
		return subscriptioncatalog.Ref{}, err
	}
	return builder.Seal(ctx)
}

func (server *Server) commitSubscriptionCatalog(ctx context.Context, subscription map[string]any, fingerprint string, ref subscriptioncatalog.Ref, base subscriptionCatalogBase, headers http.Header, channel subscriptionRefreshChannel, createStandalone bool) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	id := subscriptionText(subscription["id"])
	var newDraft map[string]any
	if createStandalone {
		var result map[string]any
		var err error
		newDraft, result, err = server.prepareStandaloneDraft(ctx, subscription, fingerprint)
		if err != nil || result != nil {
			return result, err
		}
	} else if guard, _ := ctx.Value(subscriptionCatalogDraftGuardKey{}).(string); guard != "" {
		draft, err := server.getDraft()
		if err != nil {
			return nil, err
		}
		matched := false
		for _, item := range collectionArray(draft["subscriptions"]) {
			current, _ := item.(map[string]any)
			if subscriptionText(current["id"]) == id {
				matched = mustSubscriptionSettingsRevision(current) == guard
				break
			}
		}
		if !matched {
			return nil, errSubscriptionSourceChanged
		}
	} else if len(base.activeConfig) != 0 {
		for _, item := range collectionArray(base.activeConfig["subscriptions"]) {
			current, _ := item.(map[string]any)
			if subscriptionText(current["id"]) == id && mustSubscriptionSourceRevision(current) != mustSubscriptionSourceRevision(subscription) {
				return nil, errSubscriptionSourceChanged
			}
		}
	}
	// Admission is checked before the potentially slow compatibility snapshot;
	// the existing source/active/snapshot checks below run again after it.
	if err := server.subscriptionCatalogCompatibilityAdmission(base); err != nil {
		return nil, err
	}
	if !channel.unchanged {
		if err := server.ensureSubscriptionCatalogCompatibility(ctx, base.activeConfig); err != nil {
			return nil, err
		}
	}
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		return nil, err
	}
	current, _ := state[base.entryKey].(map[string]any)
	revision, err := revisionFor(current)
	if err != nil || revision != base.entryRevision {
		return nil, errSubscriptionCommitBusy
	}
	active, err := server.repository.activeRevision()
	if err != nil || active != base.activeRevision {
		return nil, errSubscriptionCommitBusy
	}
	metadata, err := server.repository.metadata()
	if err != nil {
		return nil, err
	}
	metadataRevision, err := revisionFor(metadata)
	if err != nil || metadataRevision != base.metadataRevision {
		return nil, errSubscriptionCommitBusy
	}
	if base.snapshotName != "" {
		snapshot, err := server.repository.auxiliary(base.snapshotName)
		if err != nil {
			return nil, err
		}
		snapshotRevision, err := revisionFor(snapshot)
		if err != nil || snapshotRevision != base.snapshotRevision {
			return nil, errSubscriptionCommitBusy
		}
		if len(snapshot) == 0 && !channel.unchanged {
			if err = server.saveSubscriptionSnapshot(base.activeRevision, base.activeNodes); err != nil {
				return nil, err
			}
		}
	}
	// No cancellation after the durable pointer replacement starts. All files
	// are complete and integrity-checked; a failure retains the prior pointer.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	provider := subscriptionProviderMetadata(headers)
	if channel.unchanged {
		for key, value := range subscriptionObject(current["provider"]) {
			if _, present := provider[key]; !present {
				provider[key] = value
			}
		}
	}
	refreshedAt := server.now().UTC().Format(time.RFC3339Nano)
	refBytes, err := canonicalJSON(ref)
	if err != nil {
		return nil, err
	}
	refObject, err := decodeObject(refBytes)
	if err != nil {
		return nil, err
	}
	state[base.entryKey] = map[string]any{"source_revision": mustSubscriptionSourceRevision(subscription), "subscription_id": id, "fingerprint": fingerprint, "refreshed_at": refreshedAt, "catalog_ref": refObject, "provider": provider, "update_channel": map[string]any{"kind": channel.Kind, "outbound": channel.Outbound, "label": channel.Label}}
	if validator := channel.validator; validSubscriptionETag(validator.etag) && safeRevision(validator.key) {
		objectAt(state, base.entryKey)["http_validator"] = map[string]any{"etag": validator.etag, "key": validator.key, "compatible": validator.compatible}
	}
	if subscriptionUsesLocalImport(subscription) {
		objectAt(state, base.entryKey)["source_kind"] = subscription["source_kind"]
	}
	if err = server.repository.saveAuxiliary("subscription-nodes", state); err != nil {
		// Rename is the visibility boundary. A directory-sync/cache failure can
		// happen after it; never report that the old pointer was retained when
		// a fresh disk read proves a complete new catalog is already visible.
		path := filepath.Join(server.repository.root, "subscription-nodes.json")
		actual, readErr := readJSONObject(path)
		if readErr == nil && equalJSONObject(actual, state) {
			server.repository.mu.Lock()
			delete(server.repository.cache, path)
			server.repository.subscriptionMetadataCache = cachedSubscriptionMetadata{}
			server.repository.mu.Unlock()
			return nil, subscriptionCatalogPublicationUnconfirmed{cause: err}
		}
		return nil, err
	}
	if createStandalone {
		// The catalog and its source-scoped pointer are durable first. Publishing
		// the draft is the only step that makes this new source visible.
		input, _ := ctx.Value(newImportContextKey{}).(*newSubscriptionImport)
		if input != nil && len(input.secrets) > 0 {
			undo, err := server.writeEntitySecrets(input.secrets)
			if err != nil {
				return nil, err
			}
			result, err := server.publishStandaloneDraft(newDraft, subscription, state, current, ref)
			var uncertain subscriptionCatalogPublicationUnconfirmed
			if err != nil && !errors.As(err, &uncertain) {
				err = errors.Join(err, undo())
			}
			return result, err
		}
		return server.publishStandaloneDraft(newDraft, subscription, state, current, ref)
	}
	if !channel.unchanged {
		select {
		case server.subscriptionWake <- struct{}{}:
		default:
		}
	}
	return map[string]any{"ok": true, "subscription_id": id, "nodes": int(ref.Count), "fingerprint": fingerprint, "provider": provider, "refreshed_at": refreshedAt, "update_channel": map[string]any{"kind": channel.Kind, "outbound": channel.Outbound, "label": channel.Label}, "activated": false, "unchanged": channel.unchanged, "message": subscriptionRefreshActivationMessage(base.activeConfig, subscription)}, nil
}

func (server *Server) importSubscriptionCatalog(ctx context.Context, subscription map[string]any, body []byte, headers http.Header, maxNodes int, channel subscriptionRefreshChannel, createStandalone bool) (result map[string]any, resultErr error) {
	defer func() {
		if resultErr == nil {
			return
		}
		var parsed *subscriptionParseError
		var committed subscriptionCommitError
		if errors.As(resultErr, &parsed) || errors.As(resultErr, &committed) || errors.Is(resultErr, context.Canceled) || errors.Is(resultErr, context.DeadlineExceeded) {
			return
		}
		// Local catalog storage or identity errors are not invalid provider data.
		resultErr = subscriptionCommitError{err: resultErr}
	}()
	scratch, cleanup, err := server.catalogScratch()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	fingerprintBytes := sha256.Sum256(body)
	rejectedGroups := make(map[string]bool)
	rawRef, stats, err := server.buildRawSubscriptionCatalog(ctx, subscription, body, maxNodes, scratch, rejectedGroups)
	if err != nil {
		var parsed *subscriptionParseError
		if stats.SkippedNodes != 0 && errors.As(err, &parsed) {
			return nil, subscriptionImportRejection{err: err, stats: stats}
		}
		return nil, err
	}
	raw, err := subscriptioncatalog.Open(scratch, rawRef)
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	base, err := server.subscriptionCatalogBase(subscription, createStandalone)
	if err != nil {
		return nil, err
	}
	entry, previousRows := base.entry, base.previousRows
	if !subscriptionInventoryMatchesSource(subscription, entry) {
		entry = nil
	}
	for _, candidate := range objects(base.activeConfig["subscriptions"]) {
		if subscriptionText(candidate["id"]) != subscriptionText(subscription["id"]) {
			continue
		}
		if subscriptionUsesLocalImport(candidate) != subscriptionUsesLocalImport(subscription) ||
			subscriptionUsesLocalImport(subscription) && mustSubscriptionSourceRevision(candidate) != mustSubscriptionSourceRevision(subscription) {
			previousRows = nil
		}
		break
	}
	old, closeOld, err := server.openPreviousSubscriptionCatalog(ctx, subscription, entry, nil, false, scratch)
	if err != nil {
		return nil, err
	}
	defer closeOld()
	applied, closeApplied, err := server.openPreviousSubscriptionCatalog(ctx, subscription, nil, previousRows, true, scratch)
	if err != nil {
		return nil, err
	}
	defer closeApplied()
	ref, err := server.reconcileSubscriptionCatalog(ctx, subscription, raw, old, applied, rejectedGroups)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil || result["replayed"] == true {
			server.cleanupUnpublishedSubscriptionCatalog(ctx, ref)
		}
	}()
	reader, release, err := server.secrets.catalogReaders.acquire(server.secrets.subscriptionCatalogRoot(), ref)
	if err != nil {
		return nil, err
	}
	defer release()
	countries, cities, pending, err := subscriptionCatalogLocations(ctx, reader, subscription)
	if err != nil {
		return nil, err
	}
	result, err = server.commitSubscriptionCatalog(ctx, subscription, hex.EncodeToString(fingerprintBytes[:]), ref, base, headers, channel, createStandalone)
	if err != nil {
		return nil, subscriptionCommitError{err: err}
	}
	// Summary contains only distinct display strings, not node definitions.
	// Keep it out of the small durable pointer document.
	result["countries"], result["cities"], result["locations_pending"] = countries, cities, pending
	stats.addSkipDiagnostics(result)
	return result, nil
}

func subscriptionCatalogLocations(ctx context.Context, reader *subscriptioncatalog.Reader, subscription map[string]any) ([]string, []string, int, error) {
	countrySet, citySet := make(map[string]bool), make(map[string]bool)
	pending := 0
	err := reader.WalkMetadata(ctx, func(row subscriptioncatalog.MetadataRecord) error {
		var node map[string]any
		if json.Unmarshal(row.Data, &node) != nil {
			return errors.New("invalid subscription catalog metadata")
		}
		node = withSubscriptionLocationOverride(node, subscription)
		if country := subscriptionText(node["country"]); country != "" {
			countrySet[country] = true
		}
		if city := subscriptionText(node["city"]); city != "" {
			citySet[city] = true
		} else {
			pending++
		}
		return nil
	})
	countries, cities := make([]string, 0, len(countrySet)), make([]string, 0, len(citySet))
	for country := range countrySet {
		countries = append(countries, country)
	}
	for city := range citySet {
		cities = append(cities, city)
	}
	sort.Strings(countries)
	sort.Slice(cities, func(i, j int) bool { return strings.ToLower(cities[i]) < strings.ToLower(cities[j]) })
	return countries, cities, pending, err
}
