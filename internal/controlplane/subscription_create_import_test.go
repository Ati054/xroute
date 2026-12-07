package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func submitInitialImport(t *testing.T, server *Server, cookie *http.Cookie, csrf string, item map[string]any, body string) *httptest.ResponseRecorder {
	t.Helper()
	var stream bytes.Buffer
	writer := multipart.NewWriter(&stream)
	settings, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("item", string(settings)); err != nil {
		t.Fatal(err)
	}
	if item["source_kind"] == "file" {
		part, err := writer.CreateFormFile("file", "subscription.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, apiPrefix+"/subscriptions/import", &stream)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set(csrfHeader, csrf)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if strings.Contains(response.Body.String(), "private-url") || strings.Contains(response.Body.String(), catalogIntegrationUUID) {
		t.Fatal("subscription credentials exposed")
	}
	return response
}

func TestInitialImportResetRestoresActiveLegacyCatalog(t *testing.T) {
	for _, kind := range []string{"url", "file"} {
		t.Run(kind, func(t *testing.T) {
			server, cookie, csrf := catalogIntegrationServer(t, "existing")
			headers := map[string]string{csrfHeader: csrf}
			const id = "same-source"
			const endpoint = apiPrefix + "/subscriptions/" + id
			uri := func(label string) string {
				return "vless://" + catalogIntegrationUUID + "@" + strings.ToLower(label) + ".example.test:443?security=tls#" + label
			}
			body := uri("Original")
			server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) { return []byte(body), nil, nil }
			item := map[string]any{"id": id, "display_name": "Active", "source_kind": kind, "enabled": true}
			if kind == "url" {
				item["url"] = "https://feeds.example.test/old"
				item["refresh_via_direct"] = true
				item["refresh_via_vpn"] = false
			}
			requireOK := func(response *httptest.ResponseRecorder) map[string]any {
				t.Helper()
				if response.Code != http.StatusOK {
					t.Fatalf("status %d: %s", response.Code, response.Body.String())
				}
				return decodeResponse(t, response)
			}
			oldItem := objectCopy(requireOK(performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", item, headers, cookie))["item"])
			if kind == "url" {
				requireOK(performRequest(t, server, http.MethodPost, endpoint+"/refresh", nil, headers, cookie))
			} else {
				req := httptest.NewRequest(http.MethodPut, endpoint+"/refresh", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/octet-stream")
				req.Header.Set(csrfHeader, csrf)
				req.Header.Set("X-XRoute-File-Source", subscriptionText(oldItem["file_source_id"]))
				req.AddCookie(cookie)
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				requireOK(rec)
			}
			assertNode := func(label string) {
				t.Helper()
				nodes := objects(requireOK(performRequest(t, server, http.MethodGet, endpoint+"/nodes", nil, nil, cookie))["nodes"])
				if len(nodes) != 1 || nodes[0]["label"] != label {
					t.Fatalf("expected one %s node", label)
				}
			}
			assertNode("Original")
			active, err := server.getDraft()
			if err != nil {
				t.Fatal(err)
			}
			rev, err := server.repository.stageGeneration(active)
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := server.repository.auxiliary("subscription-nodes")
			if err != nil {
				t.Fatal(err)
			}
			if err = server.saveSubscriptionSnapshot(rev, runtimeSubscriptionNodes(active, inventory)); err != nil {
				t.Fatal(err)
			}
			if err = server.repository.commitActive(commitMetadata{Revision: rev, RuntimeRevision: strings.Repeat("1", 64), NodeSnapshotRevision: rev, Actor: "test", CommittedAt: server.now()}); err != nil {
				t.Fatal(err)
			}
			requireOK(performRequest(t, server, http.MethodDelete, endpoint, nil, headers, cookie))
			item["display_name"] = "Replacement"
			if kind == "url" {
				item["url"] = "https://feeds.example.test/new"
			}
			body = uri("Replacement")
			requireOK(submitInitialImport(t, server, cookie, csrf, item, body))
			assertNode("Replacement")
			requireOK(performRequest(t, server, http.MethodPost, apiPrefix+"/drafts/reset", nil, headers, cookie))
			assertNode("Original")
			got, err := server.repository.activeRevision()
			if err != nil || got != rev {
				t.Fatal("active revision changed")
			}
		})
	}
}

func TestInitialSubscriptionImportIsAtomicAndReplayable(t *testing.T) {
	for _, kind := range []string{"url", "file"} {
		t.Run(kind, func(t *testing.T) {
			server, cookie, csrf := catalogIntegrationServer(t, "existing")
			draft, err := server.getDraft()
			if err != nil {
				t.Fatal(err)
			}
			body := "invalid"
			fetchCount := 0
			server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) {
				fetchCount++
				return []byte(body), nil, nil
			}
			item := map[string]any{"id": "atomic-import", "source_kind": kind, "display_name": "Import", "enabled": true}
			if kind == "url" {
				item["url"] = "https://feeds.example.test/private-url"
				item["refresh_via_direct"] = true
				item["refresh_via_vpn"] = false
			}
			importSource := func() *httptest.ResponseRecorder { return submitInitialImport(t, server, cookie, csrf, item, body) }
			if response := importSource(); response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("invalid source: %d", response.Code)
			}
			after, err := server.getDraft()
			if err != nil || !equalJSONObject(draft, after) {
				t.Fatal("failed import changed the draft")
			}
			body = "vless://" + catalogIntegrationUUID + "@atomic.example.test:443?security=tls#First\nvless://" + catalogIntegrationUUID + "@second.example.test:443?security=tls#Second"
			first := importSource()
			if first.Code != 200 {
				t.Fatalf("valid import: %d %s", first.Code, first.Body.String())
			}
			created := decodeResponse(t, first)
			count, _ := numberToInt64(created["nodes"])
			if count != 2 {
				t.Fatalf("imported %d nodes", count)
			}
			beforeReplay := fetchCount
			if kind == "url" {
				body = "provider contents changed"
			}
			again := importSource()
			if again.Code != 200 {
				t.Fatalf("replay: %d %s", again.Code, again.Body.String())
			}
			replay := decodeResponse(t, again)
			if replay["replayed"] != true || replay["revision"] != created["revision"] || fetchCount != beforeReplay {
				t.Fatal("replay fetched again or changed the source")
			}
			if kind == "file" {
				body = "different file"
			} else {
				item["url"] = "https://other.example.test/feed"
			}
			if response := importSource(); response.Code != 409 {
				t.Fatalf("conflicting source: %d", response.Code)
			}
		})
	}
}
