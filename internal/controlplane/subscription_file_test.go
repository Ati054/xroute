package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

func TestFileSubscriptionImportReplacementAndFailedUpload(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "remote")
	server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) {
		t.Fatal("file import attempted to download a URL")
		return nil, nil, nil
	}
	headers := map[string]string{csrfHeader: csrf}
	const filePath = apiPrefix + "/subscriptions/local-file"
	create := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", map[string]any{
		"id": "local-file", "display_name": "Imported endpoints", "source_kind": "file",
		"max_download_bytes": 1024,
	}, headers, cookie)
	if create.Code != http.StatusOK {
		t.Fatalf("create file source: status=%d", create.Code)
	}
	item := objectCopy(decodeResponse(t, create)["item"])
	if !subscriptionUsesLocalImport(item) || item["url_secret_ref"] != nil || item["file_source_id"] == nil {
		t.Fatal("file source did not receive an independent identity")
	}
	sourceID := subscriptionText(item["file_source_id"])

	upload := func(id, body, token string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPut, apiPrefix+"/subscriptions/"+id+"/refresh", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/octet-stream")
		request.Header.Set("X-XRoute-File-Source", sourceID)
		request.Header.Set(csrfHeader, token)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		return response
	}
	const first = `{"outbounds":[{"protocol":"vless","tag":"edge","settings":{"address":"edge.example.test","port":443,"id":"` + catalogIntegrationUUID + `","encryption":"none"}}]}`
	if code := upload("local-file", first, "invalid").Code; code != http.StatusForbidden {
		t.Fatalf("upload accepted an invalid CSRF token: %d", code)
	}
	if code := upload("remote", first, csrf).Code; code != http.StatusConflict {
		t.Fatalf("upload accepted into a URL source: %d", code)
	}
	if code := upload("local-file", first, csrf).Code; code != http.StatusOK {
		t.Fatalf("file import failed: %d", code)
	}
	entry, original := catalogIntegrationEntry(t, server, "local-file")
	if subscriptionText(objectCopy(entry["update_channel"])["kind"]) != "file" || original.Count != 1 {
		t.Fatal("catalog was not published as a file import")
	}
	if code := upload("local-file", "[", csrf).Code; code != http.StatusUnprocessableEntity {
		t.Fatalf("bad file returned %d", code)
	}
	const invalidReality = `{"protocol":"vless","settings":{"address":"private.example.test","port":443,"id":"` + catalogIntegrationUUID + `"},"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"publicKey":"private-fixture-key","shortId":"private-fixture-id"}}}`
	failed := upload("local-file", invalidReality, csrf)
	if failed.Code != http.StatusUnprocessableEntity || strings.Contains(failed.Body.String(), "private") {
		t.Fatal("failure did not protect provider values")
	}
	issues := objects(objectCopy(decodeResponse(t, failed)["error"])["details"])
	if len(issues) != 1 || issues[0]["code"] != "invalid_xray_reality" {
		t.Fatal("missing import failure diagnostic")
	}
	reasons := objectCopy(issues[0]["skip_reasons"])
	for _, key := range []string{"reality_key", "reality_short_id"} {
		if n, ok := numberToInt64(reasons[key]); !ok || n != 1 {
			t.Fatalf("missing failure counter %s", key)
		}
	}
	if code := upload("local-file", strings.Repeat("x", 1025), csrf).Code; code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized file returned %d", code)
	}
	if code := performRequest(t, server, http.MethodPost, filePath+"/refresh", nil, headers, cookie).Code; code != http.StatusConflict {
		t.Fatalf("tried to refresh a file source remotely: %d", code)
	}
	_, afterFailure := catalogIntegrationEntry(t, server, "local-file")
	if afterFailure.Generation != original.Generation {
		t.Fatal("failed upload replaced the working catalog")
	}

	rename := performRequest(t, server, http.MethodPut, filePath, map[string]any{
		"id": "local-file", "display_name": "Renamed", "source_kind": "file", "max_download_bytes": 1024, "file_source_id": sourceID,
	}, headers, cookie)
	if rename.Code != http.StatusOK {
		t.Fatalf("rename file source: %d", rename.Code)
	}
	renamed := objectCopy(decodeResponse(t, rename)["item"])
	if mustSubscriptionSourceRevision(item) != mustSubscriptionSourceRevision(renamed) ||
		mustSubscriptionSettingsRevision(item) == mustSubscriptionSettingsRevision(renamed) {
		t.Fatal("rename lost the catalog identity or failed to change the admission guard")
	}
	replacement := strings.NewReplacer("edge.example.test", "replacement.example.test", `"tag":"edge"`, `"tag":"replacement"`).Replace(first)
	if code := upload("local-file", replacement, csrf).Code; code != http.StatusOK {
		t.Fatalf("replacement failed: %d", code)
	}
	replacementEntry, afterReplacement := catalogIntegrationEntry(t, server, "local-file")
	if afterReplacement.Generation == original.Generation {
		t.Fatal("replacement did not publish a new catalog")
	}
	public := performRequest(t, server, http.MethodGet, filePath+"/nodes", nil, nil, cookie)
	if public.Code != http.StatusOK || strings.Contains(public.Body.String(), catalogIntegrationUUID) ||
		!strings.Contains(public.Body.String(), `"label":"replacement"`) {
		t.Fatalf("public replacement inventory is invalid: status=%d", public.Code)
	}
	private, _ := catalogIntegrationPrivateRecord(t, server, replacementEntry)
	if private["server"] != "replacement.example.test" {
		t.Fatal("private catalog retained the previous endpoint")
	}

	if response := performRequest(t, server, http.MethodDelete, filePath, nil, headers, cookie); response.Code != http.StatusOK {
		t.Fatal("could not delete file source")
	}
	if response := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", map[string]any{
		"id": "local-file", "display_name": "Recreated", "source_kind": "file",
	}, headers, cookie); response.Code != http.StatusOK {
		t.Fatal("could not recreate file source")
	}
	if code := upload("local-file", first, csrf).Code; code != http.StatusConflict {
		t.Fatalf("stale upload replaced the recreated source: %d", code)
	}
	draft, err := server.getDraft()
	if err != nil {
		t.Fatal(err)
	}
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		t.Fatal(err)
	}
	if inherited := runtimeSubscriptionNodes(draft, state); len(inherited) != 0 {
		t.Fatal("apply would inherit the catalog from the removed file source")
	}
}

func TestStandaloneServerUsesOneLocalLink(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "remote")
	server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) {
		t.Fatal("server import attempted a remote download")
		return nil, nil, nil
	}
	const path = apiPrefix + "/subscriptions/standalone"
	headers := map[string]string{csrfHeader: csrf}
	baseline, err := server.getDraft()
	if err != nil {
		t.Fatal(err)
	}
	bad := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", map[string]any{
		"id": "standalone", "display_name": "Office server", "source_kind": "server", "server_link": "vless://invalid",
	}, headers, cookie)
	if bad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid server link must be rejected before creating the source: %d", bad.Code)
	}
	const link = "vless://" + catalogIntegrationUUID + "@standalone.example.test:443?security=tls#Office"
	create := map[string]any{
		"id": "standalone", "display_name": "Office server", "source_kind": "server", "server_link": link,
	}
	if got, _ := server.getDraft(); !equalJSONObject(got, baseline) {
		t.Fatal("invalid import changed the draft")
	}
	response := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", create, headers, cookie)
	if response.Code != http.StatusOK {
		t.Fatalf("create server source: %d", response.Code)
	}
	created := decodeResponse(t, response)
	source := objectCopy(created["item"])
	if subscriptionText(source["file_source_id"]) == "" || source["url_secret_ref"] != nil || source["server_link"] != nil {
		t.Fatal("standalone source must use a local catalog identity")
	}
	upload := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPut, path+"/refresh", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/octet-stream")
		request.Header.Set("X-XRoute-File-Source", subscriptionText(source["file_source_id"]))
		request.Header.Set(csrfHeader, csrf)
		request.AddCookie(cookie)
		result := httptest.NewRecorder()
		server.ServeHTTP(result, request)
		return result
	}
	getCatalog := func() (map[string]any, subscriptioncatalog.Ref) {
		state, err := server.repository.auxiliary("subscription-nodes")
		if err != nil {
			t.Fatal(err)
		}
		entry := objectCopy(state[standaloneInventoryKey(source)])
		ref, err := decodeSubscriptionCatalogRef(entry["catalog_ref"])
		if err != nil {
			t.Fatal(err)
		}
		return entry, ref
	}
	entry, catalog := getCatalog()
	if catalog.Count != 1 || entry["source_kind"] != "server" || !subscriptionInventoryMatchesSource(source, entry) {
		t.Fatal("server was not stored as a routable local source")
	}
	retry := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", create, headers, cookie)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry after lost response: %d", retry.Code)
	}
	replayed := decodeResponse(t, retry)
	if replayed["replayed"] != true || replayed["revision"] != created["revision"] || !reflect.DeepEqual(replayed["item"], created["item"]) {
		t.Fatal("retry did not return the same completed draft and source identity")
	}
	different := cloneJSONObject(create)
	different["server_link"] = "vless://" + catalogIntegrationUUID + "@different.example.test:443?security=tls#Other"
	if result := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", different, headers, cookie); result.Code != http.StatusConflict {
		t.Fatalf("changed link reused an existing ID: %d", result.Code)
	}
	status := performRequest(t, server, http.MethodGet, apiPrefix+"/status?view=subscriptions", nil, nil, cookie)
	metadata := objectCopy(decodeResponse(t, status)["subscriptions"])
	if metadata["standalone"] == nil || metadata[standaloneInventoryKey(source)] != nil {
		t.Fatal("status must use the visible source ID rather than the private inventory key")
	}
	if result := upload(link); result.Code != http.StatusOK {
		t.Fatalf("reimport the same server: %d", result.Code)
	}
	_, repeated := getCatalog()
	if repeated.Generation != catalog.Generation {
		t.Fatal("reimporting the same server modified an unchanged catalog")
	}
	for _, value := range []string{link + "\n" + link, `{"outbounds":[]}`, "vless://invalid"} {
		if result := upload(value); result.Code != http.StatusUnprocessableEntity || strings.Contains(result.Body.String(), catalogIntegrationUUID) {
			t.Fatalf("invalid server payload returned %d", result.Code)
		}
	}
	_, after := getCatalog()
	if after.Generation != catalog.Generation {
		t.Fatal("invalid replacement changed the live server catalog")
	}
	if result := performRequest(t, server, http.MethodPost, path+"/refresh", nil, headers, cookie); result.Code != http.StatusConflict {
		t.Fatalf("external refresh of a server returned %d", result.Code)
	}
	if result := performRequest(t, server, http.MethodGet, path+"/nodes", nil, nil, cookie); result.Code != http.StatusOK || strings.Contains(result.Body.String(), catalogIntegrationUUID) || !strings.Contains(result.Body.String(), `"label":"Office"`) {
		t.Fatalf("standalone node inventory is invalid: %d", result.Code)
	}
	getNode := func() map[string]any {
		response := performRequest(t, server, http.MethodGet, path+"/nodes", nil, nil, cookie)
		if response.Code != http.StatusOK {
			t.Fatalf("read server catalog: %d", response.Code)
		}
		return objectCopy(collectionArray(decodeResponse(t, response)["nodes"])[0])
	}
	first := getNode()
	if first["source_type"] != "standalone-server" || subscriptionText(first["location_key"]) == "" {
		t.Fatal("server catalog is missing the standalone selection identity")
	}
	if result := upload("socks5://example-user:example-password@replacement.example.test:1080#Renamed"); result.Code != http.StatusOK {
		t.Fatalf("replace standalone server with a new protocol: %d", result.Code)
	}
	replacement := getNode()
	if replacement["location_key"] != first["location_key"] || replacement["label"] != "Renamed" || replacement["protocol"] != "socks" {
		t.Fatalf("replacing the server changed its route key or did not publish the new node: %v", replacement)
	}

	// Rewind only the draft to model a stop between durable catalog staging
	// and publication of the source. The surviving catalog must stay invisible.
	oldDraft, err := server.getDraft()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.repository.saveDraft(baseline); err != nil {
		t.Fatal(err)
	}
	if result := performRequest(t, server, http.MethodGet, path+"/nodes", nil, nil, cookie); result.Code != http.StatusNotFound {
		t.Fatalf("unpublished source is visible: %d", result.Code)
	}
	result := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", create, headers, cookie)
	if result.Code != http.StatusOK {
		t.Fatalf("retry after interrupted publication: %d", result.Code)
	}
	newSource := objectCopy(decodeResponse(t, result)["item"])
	if newSource["file_source_id"] == source["file_source_id"] {
		t.Fatal("retry must use a fresh scoped identity when the draft was never published")
	}
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		t.Fatal(err)
	}
	oldNodes := runtimeSubscriptionNodes(oldDraft, state)
	_, oldRef := getCatalog()
	if len(oldNodes) != 1 {
		t.Fatal("the previous configuration must still resolve exactly one catalog")
	}
	resolved, err := decodeSubscriptionCatalogRef(oldNodes[0][subscriptionCatalogSentinel])
	if err != nil || resolved != oldRef {
		t.Fatal("a new source with the same ID overwrote the prior scoped catalog")
	}
	if err := server.pruneUnusedStandalonePointers(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, err = server.repository.auxiliary("subscription-nodes")
	if err != nil || state[standaloneInventoryKey(source)] != nil || state[standaloneInventoryKey(newSource)] == nil {
		t.Fatal("retention must remove only the unpublished catalog pointer")
	}
}
