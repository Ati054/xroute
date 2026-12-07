package controlplane

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/Ati054/xroute/internal/runtimeconfig"
	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

func TestUploadedSubscriptionFormatsReachNativeCatalog(t *testing.T) {
	const wgKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const wgProfile = `[Interface]
PrivateKey = ` + wgKey + `
Address = 10.77.0.2/32

[Peer]
PublicKey = ` + wgKey + `
Endpoint = wg.example.test:51820
AllowedIPs = 0.0.0.0/0, ::/0
PersistentKeepalive = 25
`
	const native = `{
		"outbounds":[
			{"protocol":"vmess","settings":{"vnext":[{"address":"vm.example.test","port":443,"users":[{"id":"` + catalogIntegrationUUID + `","security":"auto"}]}]}},
			{"protocol":"masque","settings":{"address":"masque.example.test","port":443},"streamSettings":{"network":"masque","security":"tls","masqueSettings":{"path":"/"}}}
		]
	}`
	const clash = `proxies:
  - name: Shadowsocks TEST
    type: ss
    server: ss.example.test
    port: 8388
    cipher: aes-128-gcm
    password: fixture-secret
  - name: Trojan TEST
    type: trojan
    server: tr.example.test
    port: 443
    password: fixture-secret
    sni: tr.example.test
    network: ws
    ws-opts:
      path: /fixture
      headers: {Host: tr.example.test}
`
	const singBox = `{"outbounds":[{"type":"socks","tag":"Local test SOCKS","server":"socks.example.test","server_port":1080,"username":"fixture-user","password":"fixture-secret"}]}`
	const fullClash = "mixed-port: 7890\ndns:\n  enable: true\n  nameserver:\n    - 1.1.1.1\n" + clash
	const sip008 = `{"version":1,"servers":[{"id":"fixture","remarks":"Outline fixture","server":"outline.example.test","server_port":8388,"method":"aes-256-gcm","password":"fixture-secret"}]}`
	const hopLink = "hy2://fixture-secret@[2001:4860::1234]:24000-24010,24443?obfs=salamander&obfs-password=fixture-secret&hop-interval=10-20&upmbps=45#Hopping"
	const hopJSON = `{"outbounds":[{"type":"hysteria2","tag":"Hop profile","server":"hop.example.test","server_ports":["24000:24010","24443"],"hop_interval":"10s","hop_interval_max":"20s","password":"fixture-secret","tls":{"enabled":true}}]}`
	ech := []byte{0, 4, 0xfe, 0x0d, 0, 0}
	clashECH := fmt.Sprintf("proxies:\n  - {name: ECH test, type: vless, server: ech.example.test, port: 443, uuid: %s, tls: true, ech-opts: {enable: true, config: %q}}\n", catalogIntegrationUUID, base64.StdEncoding.EncodeToString(ech))
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "ECH CONFIGS", Bytes: ech}))
	singBoxECH := fmt.Sprintf(`{"outbounds":[{"type":"vless","tag":"ECH test","server":"ech.example.test","server_port":443,"uuid":%q,"tls":{"enabled":true,"ech":{"enabled":true,"config":%q}}}]}`, catalogIntegrationUUID, pemText)
	masqueProfile, privateMASQUE := masqueSubscriptionFixture(t)
	driveProfile, driveEncryption, driveToken := googleDriveXDriveFixture()
	const classicFragment = `{"outbounds":[
		{"tag":"tcp-fragment","protocol":"vless","settings":{"address":"tls.example.test","port":443,"id":"` + catalogIntegrationUUID + `","encryption":"none"},
		"streamSettings":{"network":"raw","security":"tls","sockopt":{"dialerProxy":"local-fragment"}}},
		{"tag":"local-fragment","protocol":"freedom","settings":{"fragment":{"packets":"tlshello","length":"20-32","interval":"1-2"}}}
	]}`
	share, err := canonicalJSON(map[string]any{"defaultContainer": "amnezia-xray", "containers": []any{
		map[string]any{"container": "amnezia-xray", "xray": map[string]any{"last_config": native}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	amnezia := amneziaSubscriptionFixture(t, share)
	wireGuardConfig, err := canonicalJSON(map[string]any{"config": wgProfile, "hostName": "wg.example.test", "port": "51820"})
	if err != nil {
		t.Fatal(err)
	}
	wireGuardShare, err := canonicalJSON(map[string]any{"defaultContainer": "amnezia-wireguard", "containers": []any{
		map[string]any{"container": "amnezia-wireguard", "wireguard": map[string]any{"last_config": string(wireGuardConfig)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	amneziaWG := amneziaSubscriptionFixture(t, wireGuardShare)
	wgLink := url.URL{Scheme: "wireguard", Host: "wg.example.test:51820", User: url.User(wgKey),
		RawQuery: url.Values{"address": {"10.77.0.2/32"}, "publickey": {wgKey}}.Encode()}
	uri := strings.Join([]string{
		"vmess://" + catalogIntegrationUUID + "@vm.example.test:443?security=tls",
		"trojan://fixture-secret@tr.example.test:443",
		"ss://aes-128-gcm:fixture-secret@ss.example.test:8388",
		"https://fixture-user:fixture-secret@http.example.test:443",
		"socks5://fixture-user:fixture-secret@socks.example.test:1080",
		wgLink.String(),
	}, "\n")
	tests := []struct {
		name, body string
		protocols  []string
	}{
		{"native", native, []string{"vmess", "masque"}},
		{"jsonc", "\ufeff// Export profile\r\n" + strings.Replace(native, "]", "],", 1), []string{"vmess", "masque"}},
		{"clash", clash, []string{"shadowsocks", "trojan"}},
		{"clash-full", fullClash, []string{"shadowsocks", "trojan"}},
		{"clash-full-base64", base64.StdEncoding.EncodeToString([]byte(fullClash)), []string{"shadowsocks", "trojan"}},
		{"clash-base64", base64.StdEncoding.EncodeToString([]byte(clash)), []string{"shadowsocks", "trojan"}},
		{"sing-box", singBox, []string{"socks"}},
		{"sip008", sip008, []string{"shadowsocks"}},
		{"legacy-fragment", classicFragment, []string{"vless"}},
		{"wireguard-quick", wgProfile, []string{"wireguard"}},
		{"amnezia", amnezia, []string{"vmess", "masque"}},
		{"amnezia-wireguard", amneziaWG, []string{"wireguard"}},
		{"mixed-uri", uri, []string{"vmess", "trojan", "shadowsocks", "http", "socks", "wireguard"}},
		{"hysteria-hop-uri", hopLink, []string{"hysteria"}},
		{"hysteria-hop-sing-box", hopJSON, []string{"hysteria"}},
		{"ech-clash", clashECH, []string{"vless"}},
		{"ech-sing-box", singBoxECH, []string{"vless"}},
		{"masque-profile", masqueProfile, []string{"masque"}},
		{"xdrive-google-drive", driveProfile, []string{"vless"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, cookie, csrf := catalogIntegrationServer(t, "unused-url")
			const path = apiPrefix + "/subscriptions/file-profile"
			response := performRequest(t, server, http.MethodPost, apiPrefix+"/subscriptions", map[string]any{
				"id": "file-profile", "display_name": "Uploaded profile", "source_kind": "file",
			}, map[string]string{csrfHeader: csrf}, cookie)
			if response.Code != http.StatusOK {
				t.Fatalf("create file source: %d", response.Code)
			}
			source := subscriptionObject(decodeResponse(t, response)["item"])
			request := httptest.NewRequest(http.MethodPut, path+"/refresh", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/octet-stream")
			request.Header.Set("X-XRoute-File-Source", subscriptionText(source["file_source_id"]))
			request.Header.Set(csrfHeader, csrf)
			request.AddCookie(cookie)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("upload status: %d (%s)", response.Code, response.Body)
			}
			_, ref := catalogIntegrationEntry(t, server, "file-profile")
			reader, err := subscriptioncatalog.Open(server.secrets.subscriptionCatalogRoot(), ref)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			var protocols []string
			var outbounds []json.RawMessage
			ctx := context.Background()
			err = reader.WalkMetadata(ctx, func(row subscriptioncatalog.MetadataRecord) error {
				record, err := reader.Get(ctx, row.ID)
				if err != nil {
					return err
				}
				for _, fixture := range []string{"fixture-secret", "fixture-user", catalogIntegrationUUID, wgKey, privateMASQUE, driveToken, driveEncryption} {
					if bytes.Contains(record.Metadata, []byte(fixture)) || bytes.Contains(record.Node, []byte(fixture)) {
						t.Fatal("proxy credentials escaped the private secret record")
					}
				}
				raw, err := runtimeconfig.RenderCatalogOutbound(record)
				if err != nil {
					return err
				}
				var definition struct {
					Protocol string
					Settings map[string]any
				}
				if err := json.Unmarshal(raw, &definition); err != nil {
					return err
				}
				if definition.Protocol == "wireguard" && definition.Settings["noKernelTun"] != true {
					t.Fatal("imported WireGuard can create a kernel TUN")
				}
				if test.name == "legacy-fragment" &&
					(!bytes.Contains(raw, []byte(`"type":"fragment"`)) || bytes.Contains(raw, []byte("dialerProxy"))) {
					t.Fatal("local fragment helper was not folded into the connection")
				}
				if strings.HasPrefix(test.name, "hysteria-hop") &&
					(!bytes.Contains(raw, []byte(`"type":"udphop"`)) || !bytes.Contains(raw, []byte(`"remotePorts":"24000-24010,24443"`)) ||
						!bytes.Contains(raw, []byte(`"interval":"10-20"`)) || !bytes.Contains(raw, []byte(`"port":24000`))) {
					t.Fatal("UDP hop settings were lost before rendering")
				}
				if test.name == "hysteria-hop-uri" && (!bytes.Contains(raw, []byte(`"type":"salamander"`)) || !bytes.Contains(raw, []byte(`"brutalUp":"45000000bps"`))) {
					t.Fatal("UDP hopping overwrote obfuscation or bandwidth settings")
				}
				if strings.HasPrefix(test.name, "ech-") && !bytes.Contains(raw, []byte(`"echConfigList":"`+base64.StdEncoding.EncodeToString(ech)+`"`)) {
					t.Fatal("embedded ECH config was lost before rendering")
				}
				if test.name == "masque-profile" && (!bytes.Contains(raw, []byte(`"warp"`)) || bytes.Contains(raw, []byte("fixture-account-token"))) {
					t.Fatal("MASQUE definition omitted its tunnel or included account metadata")
				}
				if test.name == "xdrive-google-drive" &&
					(!bytes.Contains(raw, []byte(`"xdriveSettings"`)) || !bytes.Contains(raw, []byte(driveToken)) || !bytes.Contains(raw, []byte(driveEncryption))) {
					t.Fatal("XDRIVE credentials or storage definition were lost before rendering")
				}
				protocols = append(protocols, definition.Protocol)
				outbounds = append(outbounds, raw)
				return nil
			})
			want := slices.Clone(test.protocols)
			slices.Sort(want)
			slices.Sort(protocols)
			if err != nil || !slices.Equal(protocols, want) {
				t.Fatalf("got protocols %v, want %v (%v)", protocols, test.protocols, err)
			}
			if xray := os.Getenv("XROUTE_TEST_XRAY"); xray != "" {
				body, err := json.Marshal(map[string]any{"outbounds": outbounds})
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(xray, "run", "-test", "-config", "stdin:")
				cmd.Stdin = bytes.NewReader(body)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("Xray rejected synthetic configuration: %v\n%s", err, output)
				}
			}
		})
	}
}

func googleDriveXDriveFixture() (profile, encryption, token string) {
	encryption = "mlkem768x25519plus.native.0rtt." + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	token = "fixture-drive-refresh-token"
	profile = fmt.Sprintf(`{"outbounds":[{"tag":"Drive fixture","protocol":"vless","settings":{"address":"www.googleapis.com","port":443,"id":%q,"encryption":%q},"mux":{"enabled":true},"streamSettings":{"method":"xdrive","security":"tls","xdriveSettings":{"service":"google-drive","remoteFolder":"fixture-folder","secrets":["fixture-user","fixture-secret",%q]}}}]}`, catalogIntegrationUUID, encryption, token)
	return profile, encryption, token
}

func TestInitialSubscriptionImportGoogleDriveXDriveURL(t *testing.T) {
	server, cookie, csrf := catalogIntegrationServer(t, "unused-url")
	profile, encryption, token := googleDriveXDriveFixture()
	server.fetchSubscription = func(context.Context, string, int) ([]byte, http.Header, error) {
		return []byte(profile), nil, nil
	}
	const id = "google-drive-profile"
	response := submitInitialImport(t, server, cookie, csrf, map[string]any{
		"id": id, "display_name": "Drive fixture", "source_kind": "url", "enabled": true,
		"url": "https://feeds.example.test/drive-profile", "refresh_via_direct": true,
	}, "")
	if response.Code != http.StatusOK {
		t.Fatalf("initial URL import returned %d", response.Code)
	}
	if body := response.Body.String(); strings.Contains(body, token) || strings.Contains(body, encryption) {
		t.Fatal("initial URL import exposed credentials")
	}
	if count, _ := numberToInt64(decodeResponse(t, response)["nodes"]); count != 1 {
		t.Fatalf("URL import produced %d nodes, want 1", count)
	}
	listed := performRequest(t, server, http.MethodGet, apiPrefix+"/subscriptions/"+id+"/nodes", nil, nil, cookie)
	if listed.Code != http.StatusOK || len(objects(decodeResponse(t, listed)["nodes"])) != 1 {
		t.Fatalf("imported URL node not listed (HTTP %d)", listed.Code)
	}
	if body := listed.Body.String(); strings.Contains(body, token) || strings.Contains(body, encryption) {
		t.Fatal("node listing exposed credentials")
	}
}

func masqueSubscriptionFixture(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := base64.StdEncoding.EncodeToString(privateDER)
	profile := fmt.Sprintf(`{"private_key":%q,"endpoint_pub_key":%q,"endpoint_v4":"192.0.2.3","ipv4":"172.16.0.2","ipv6":"2001:db8::2/128","access_token":"fixture-account-token"}`, privateKey, base64.StdEncoding.EncodeToString(publicDER))
	return profile, privateKey
}

func amneziaSubscriptionFixture(t *testing.T, data []byte) string {
	t.Helper()
	var compressed bytes.Buffer
	if err := binary.Write(&compressed, binary.BigEndian, uint32(len(data))); err != nil {
		t.Fatal(err)
	}
	w := zlib.NewWriter(&compressed)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return "vpn://" + base64.RawURLEncoding.EncodeToString(compressed.Bytes())
}

func TestSIP008SubscriptionProviderIdentity(t *testing.T) {
	makeServer := func(id, label, address string) string {
		server, err := canonicalJSON(map[string]any{
			"id": id, "remarks": label, "server": address, "server_port": 8388,
			"method": "aes-256-gcm", "password": "fixture-secret",
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(server)
	}
	parse := func(servers ...string) ([]string, error) {
		body := []byte(`{"version":1,"servers":[` + strings.Join(servers, ",") + `]}`)
		var identities []string
		_, err := walkProxySubscription(context.Background(), body, subscriptionWalkOptions{}, func(node map[string]any) error {
			identities = append(identities, stableSubscriptionIdentity(node))
			return nil
		})
		return identities, err
	}
	const providerID = "provider-record-fixture"
	before := makeServer(providerID, "Before", "previous.example.test")
	after := makeServer(providerID, "After", "current.example.test")
	other := makeServer("another-record", "After", "current.example.test")
	first, err := parse(before, before)
	if err != nil || len(first) != 1 {
		t.Fatalf("identical entries were not merged: %v, %v", first, err)
	}
	updated, err := parse(after, other)
	if err != nil || len(updated) != 2 || updated[0] != first[0] || updated[1] == updated[0] {
		t.Fatalf("provider IDs were not stable and distinct: %v, %v", updated, err)
	}
	if emitted, err := parse(before, after); err == nil || len(emitted) != 0 {
		t.Fatalf("conflicting reuse of a provider ID was not rejected: %v, %v", emitted, err)
	}
}

func TestSubscriptionRepresentationNegotiation(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		body    string
		retried bool
	}{
		{"json", 200, `{"outbounds":[]}`, false},
		{"html", 200, "<html><title>Login</title></html>", true},
		{"not-acceptable", 406, "", true},
		{"unsupported-media", 415, "", true},
		{"explicit-invalid-content", 422, `{"error":{"code":"invalid_content"}}`, true},
		{"unrelated-422", 422, `{"error":{"code":"expired"}}`, false},
		{"credentials-required", 401, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := make(chan http.Header, 2)
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				headers := request.Header.Clone()
				headers.Set("X-Test-Host", request.Host)
				calls <- headers
				if request.UserAgent() != "XRoute/0.1 (Xray-core)" {
					_, _ = response.Write([]byte("compatible"))
					return
				}
				response.WriteHeader(test.status)
				_, _ = response.Write([]byte(test.body))
			}))
			defer server.Close()
			got, _, err := fetchSubscriptionRepresentations(context.Background(), server.Client(), server.URL, "provider.example.test", 4096)
			wantCalls := 1
			if test.retried {
				wantCalls++
			}
			if len(calls) != wantCalls {
				t.Fatalf("requests=%d, want %d", len(calls), wantCalls)
			}
			native := <-calls
			if !strings.HasPrefix(native.Get("Accept"), "application/json") || native.Get("X-Test-Host") != "provider.example.test" {
				t.Fatal("native representation was requested with the wrong headers")
			}
			if test.retried {
				fallback := <-calls
				if !strings.HasPrefix(fallback.Get("Accept"), "text/plain") || fallback.Get("X-Test-Host") != "provider.example.test" ||
					err != nil || string(got) != "compatible" {
					t.Fatal("compatible request did not retain the same host and return its body")
				}
			} else if (err == nil) != (test.status == 200) {
				t.Fatalf("unexpected status classification: %v", err)
			}
		})
	}
}
