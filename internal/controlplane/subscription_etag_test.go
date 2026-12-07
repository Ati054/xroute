package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSubscriptionETagKeepsValidatedCatalogAndUpdatesUsage(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "conditional")
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		got := request.Header.Get("If-None-Match")
		switch attempt := requests.Add(1); attempt {
		case 1:
			if got != "" {
				t.Errorf("unexpected validator on first request")
			}
			response.Header().Set("ETag", `"initial-fixture"`)
			response.Header().Set("Subscription-Userinfo", "upload=1; total=100; expire=1893456000")
			_, _ = response.Write(catalogIntegrationFeed(1, catalogIntegrationUUID))
		case 2, 4, 5:
			if got != `"initial-fixture"` {
				t.Errorf("sent a validator from an uncommitted response on attempt %d", attempt)
			}
			response.Header().Set("Subscription-Userinfo", "upload=55; total=100")
			if attempt == 5 {
				response.Header().Add("ETag", `"initial-fixture"`)
				response.Header().Add("ETag", `"other-fixture"`)
			}
			response.WriteHeader(http.StatusNotModified)
		case 3:
			response.Header().Set("ETag", `"broken-fixture"`)
			_, _ = response.Write([]byte("[broken"))
		default:
			t.Errorf("unexpected request count %d", attempt)
		}
	}))
	t.Cleanup(upstream.Close)
	server.fetchSubscription = func(ctx context.Context, _ string, limit int) ([]byte, http.Header, error) {
		return fetchSubscriptionRepresentations(ctx, upstream.Client(), upstream.URL, "", limit)
	}
	refresh := func() *httptest.ResponseRecorder {
		return performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions/conditional/refresh", nil, map[string]string{csrfHeader: csrf}, cookie)
	}
	if response := refresh(); response.Code != http.StatusOK || strings.Contains(response.Body.String(), "initial-fixture") {
		t.Fatalf("initial refresh status: %d", response.Code)
	}
	_, first := catalogIntegrationEntry(t, server, "conditional")
	response := refresh()
	if response.Code != http.StatusOK || decodeResponse(t, response)["unchanged"] != true {
		t.Fatalf("conditional refresh status: %d", response.Code)
	}
	entry, reused := catalogIntegrationEntry(t, server, "conditional")
	provider := subscriptionObject(entry["provider"])
	usage, _ := numberToInt64(subscriptionObject(provider["usage"])["upload_bytes"])
	if first.Generation != reused.Generation || usage != 55 || provider["expires_at"] == nil {
		t.Fatal("304 did not retain the catalog and update only supplied provider fields")
	}
	if response := refresh(); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid body status: %d", response.Code)
	}
	if response := refresh(); response.Code != http.StatusOK {
		t.Fatalf("old validator no longer usable after invalid body: %d", response.Code)
	}
	if response := refresh(); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ambiguous validator on 304 accepted: %d", response.Code)
	}
	_, last := catalogIntegrationEntry(t, server, "conditional")
	if last.Generation != first.Generation {
		t.Fatal("failed response replaced the validated generation")
	}
}

func TestSubscriptionETagRefreshReimportsOldCatalogBeforeReusingIt(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "parser-version")
	const id = "parser-version"
	catalogIntegrationRefresh(t, server, cookie, csrf, id, catalogIntegrationFeed(1, catalogIntegrationUUID), 1893456000)
	_, old := catalogIntegrationEntry(t, server, id)
	state, err := server.repository.auxiliary("subscription-nodes")
	if err != nil {
		t.Fatal(err)
	}
	entry := subscriptionObject(state[id])
	revision := subscriptionText(entry["source_revision"])
	sum := sha256.Sum256([]byte("subscription-http-v6\x00" + revision + "\x00https://catalog.example.test/subscription"))
	entry["http_validator"] = map[string]any{"etag": `"same-body"`, "key": hex.EncodeToString(sum[:]), "compatible": false}
	if err := server.repository.saveAuxiliary("subscription-nodes", state); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("ETag", `"same-body"`)
		if got := request.Header.Get("If-None-Match"); requests.Add(1) == 1 {
			if got != "" {
				t.Error("sent a validator from before the parser change")
			}
			_, _ = response.Write([]byte(`proxy-providers:
  local:
    type: inline
    payload:
      - {name: edge, type: socks5, server: edge.example.test, port: 1080}
proxy-groups:
  - {name: Fixture Group, type: select, include-all-providers: true, filter: "^edge$"}
`))
		} else {
			if got != `"same-body"` {
				t.Error("did not reuse the validator from the reimport")
			}
			response.WriteHeader(http.StatusNotModified)
		}
	}))
	defer upstream.Close()
	server.fetchSubscription = func(ctx context.Context, _ string, limit int) ([]byte, http.Header, error) {
		return fetchSubscriptionRepresentations(ctx, upstream.Client(), upstream.URL, "", limit)
	}
	refreshPath := apiPrefix + "/subscriptions/" + id + "/refresh"
	for _, status := range []bool{false, true} {
		response := performRequest(t, server, http.MethodPost, refreshPath, nil, map[string]string{csrfHeader: csrf}, cookie)
		if response.Code != http.StatusOK || (decodeResponse(t, response)["unchanged"] == true) != status {
			t.Fatalf("unexpected refresh result with wantUnchanged=%v: %d", status, response.Code)
		}
		_, current := catalogIntegrationEntry(t, server, id)
		if !status && current.Generation == old.Generation {
			t.Fatal("old catalog was not rebuilt")
		}
		if status && current.Generation != old.Generation {
			t.Fatal("304 replaced the rebuilt generation")
		}
		old = current
	}
	nodes := performRequest(t, server, http.MethodGet, apiPrefix+"/subscriptions/"+id+"/nodes", nil, nil, cookie)
	if nodes.Code != http.StatusOK || !strings.Contains(nodes.Body.String(), "Fixture Group") {
		t.Fatalf("new group missing after 304: %d", nodes.Code)
	}
}

func TestSubscriptionETagNeverCrossesRepresentations(t *testing.T) {
	for _, test := range []struct {
		name       string
		prior      subscriptionHTTPValidator
		wantStatus bool
	}{
		{"compatible-only", subscriptionHTTPValidator{etag: `W/"fixture"`, compatible: true}, true},
		{"unsolicited-304", subscriptionHTTPValidator{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if attempts.Add(1) == 1 {
					if request.Header.Get("If-None-Match") != "" || request.UserAgent() != "XRoute/0.1 (Xray-core)" {
						t.Error("native representation received a compatible validator")
					}
					response.WriteHeader(http.StatusNotAcceptable)
					return
				}
				if request.Header.Get("If-None-Match") != test.prior.etag {
					t.Error("unexpected compatible validator")
				}
				response.WriteHeader(http.StatusNotModified)
			}))
			defer server.Close()
			exchange := subscriptionHTTPExchange{prior: test.prior}
			ctx := context.WithValue(context.Background(), subscriptionHTTPExchangeKey{}, &exchange)
			_, _, err := fetchSubscriptionRepresentations(ctx, server.Client(), server.URL, "", 1024)
			if exchange.unchanged != test.wantStatus || (err == nil) != test.wantStatus {
				t.Fatalf("304 handling mismatch: unchanged=%v err=%v", exchange.unchanged, err)
			}
		})
	}
}
