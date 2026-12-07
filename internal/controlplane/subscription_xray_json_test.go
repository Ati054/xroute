package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Ati054/xroute/internal/runtimeconfig"
	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

func TestXrayJSONSubscriptionRefreshPreservesNativeDefinition(t *testing.T) {
	const profile = `{"outbounds":[
		{"protocol":"vless","tag":"proxy","settings":{"vnext":[{"address":"edge.example.test","port":443,"users":[{"id":"%s","encryption":"none"}]}]},
		  "streamSettings":{"network":"tcp","security":"tls","tlsSettings":{"alpn":["h2"]},"finalmask":{"tcp":[{"type":"fragment","settings":{"packets":"tlshello","length":"20-32","delay":"1-2"}}]}}},
		{"protocol":"freedom","tag":"direct"},{"protocol":"dns","tag":"dns"}]}`
	const second = `{"outbounds":[{"protocol":"vless","tag":"proxy","settings":{"address":"other.example.test","port":443,"id":"` + catalogIntegrationUUID + `","encryption":"none"},
		"streamSettings":{"network":"xhttp","security":"tls","xhttpSettings":{"path":"/connect","extra":{"headers":{"X-Test":"private-fixture-header"}}}}}]}`
	const rotated = "123e4567-e89b-42d3-a456-426614174001"
	server, cookie, csrf := catalogIntegrationServer(t, "native-json")
	ctx := context.Background()

	read := func(body string) (subscriptioncatalog.Ref, map[string]string, map[string]string) {
		t.Helper()
		catalogIntegrationRefresh(t, server, cookie, csrf, "native-json", []byte(body), 0)
		_, ref := catalogIntegrationEntry(t, server, "native-json")
		reader, err := subscriptioncatalog.Open(server.secrets.subscriptionCatalogRoot(), ref)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		ids, definitions := make(map[string]string), make(map[string]string)
		err = reader.WalkMetadata(ctx, func(row subscriptioncatalog.MetadataRecord) error {
			var metadata struct{ Server string }
			if err := json.Unmarshal(row.Data, &metadata); err != nil {
				return err
			}
			record, err := reader.Get(ctx, row.ID)
			if err != nil {
				return err
			}
			rendered, err := runtimeconfig.RenderCatalogOutbound(record)
			if err != nil {
				return err
			}
			ids[metadata.Server], definitions[metadata.Server] = row.ID, string(rendered)
			if strings.Contains(string(row.Data), catalogIntegrationUUID) || strings.Contains(string(row.Data), "private-fixture-header") ||
				strings.Contains(string(record.Node), "private-fixture-header") {
				t.Fatal("private outbound details appeared outside the catalog secrets")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return ref, ids, definitions
	}

	ref, ids, definitions := read("[" + fmt.Sprintf(profile, catalogIntegrationUUID) + "," + second + "]")
	if ref.Count != 2 || !strings.Contains(definitions["edge.example.test"], `"type":"fragment"`) ||
		!strings.Contains(definitions["other.example.test"], `"X-Test":"private-fixture-header"`) {
		t.Fatal("native FinalMask or XHTTP options were lost")
	}
	updated, afterIDs, afterDefinitions := read("[" + second + "," + fmt.Sprintf(profile, rotated) + "]")
	if updated.Generation == ref.Generation || afterIDs["edge.example.test"] != ids["edge.example.test"] ||
		afterIDs["other.example.test"] != ids["other.example.test"] || !strings.Contains(afterDefinitions["edge.example.test"], rotated) {
		t.Fatal("reordering or credential rotation lost selection identity or the new account")
	}
	server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) {
		return []byte(`{"outbounds":[{"tag":"proxy","Tag":"duplicate"}]}`), nil, nil
	}
	rejected := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions/native-json/refresh", nil, map[string]string{csrfHeader: csrf}, cookie)
	_, current := catalogIntegrationEntry(t, server, "native-json")
	if rejected.Code != http.StatusUnprocessableEntity || current.Generation != updated.Generation {
		t.Fatal("invalid JSON changed the working catalog")
	}
}

func TestXrayJSONSubscriptionSkipsExternalDependencies(t *testing.T) {
	makeDefinition := func(host, stream string) string {
		return fmt.Sprintf(`{"protocol":"vless","settings":{"address":%q,"port":443,"id":%q},"streamSettings":%s}`, host, catalogIntegrationUUID, stream)
	}
	body := `{"outbounds":[` + strings.Join([]string{
		makeDefinition("usable.example.test", `{"network":"tcp"}`),
		makeDefinition("linked.example.test", `{"sockopt":{"DialerProxy":"direct"}}`),
		makeDefinition("unsupported.example.test", `{"network":"fixture-transport"}`),
		makeDefinition("file.example.test", `{"tlsSettings":{"certificates":[{"CertificateFile":"private.pem"}]}}`),
		makeDefinition("nested.example.test", `{"xhttpSettings":{"extra":{"downloadSettings":{"sockopt":{"interface":"local"}}}}}`),
	}, ",") + "]}"
	var got []string
	stats, err := walkProxySubscription(context.Background(), []byte(body), subscriptionWalkOptions{}, func(node map[string]any) error {
		got = append(got, subscriptionText(node["server"]))
		return nil
	})
	if err != nil || len(got) != 1 || got[0] != "usable.example.test" || stats.SkippedNodes != 4 ||
		stats.SkipReasons != (subscriptionSkipReasons{Dependency: 1, Transport: 1}) {
		t.Fatalf("unexpected import counts: %+v, %v", stats, err)
	}
}

func TestXrayJSONSubscriptionReportsInvalidRealitySeparately(t *testing.T) {
	const publicKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	definition := func(key, shortID string) string {
		return fmt.Sprintf(`{"protocol":"vless","settings":{"address":"edge.example.test","port":443,"id":%q},
			"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"publicKey":%q,"shortId":%q}}}`, catalogIntegrationUUID, key, shortID)
	}
	good := definition(publicKey, "")
	shortKey := definition("truncated", "")
	longID := definition(publicKey, "0123456789abcdef00")
	both := definition("truncated", "not-hex")
	var emitted int
	stats, err := walkProxySubscription(context.Background(), []byte("["+good+","+shortKey+","+longID+","+both+"]"), subscriptionWalkOptions{}, func(map[string]any) error {
		emitted++
		return nil
	})
	if err != nil || emitted != 1 || stats.InvalidXrayReality != 3 || stats.SkippedNodes != 3 ||
		stats.SkipReasons != (subscriptionSkipReasons{RealityKey: 2, RealityID: 2}) {
		t.Fatalf("unexpected REALITY result: %+v, %v", stats, err)
	}
	_, err = walkProxySubscription(context.Background(), []byte(shortKey), subscriptionWalkOptions{}, func(map[string]any) error {
		t.Fatal("invalid REALITY node emitted")
		return nil
	})
	if subscriptionRefreshErrorCode(err) != "invalid_xray_reality" {
		t.Fatalf("missing specific REALITY error: %v", err)
	}
}
