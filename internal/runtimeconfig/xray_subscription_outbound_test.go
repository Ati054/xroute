package runtimeconfig

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSubscriptionXDriveGoogleStorageBoundary(t *testing.T) {
	const profile = `{"protocol":"vless","settings":{"address":"www.googleapis.com","port":443},"mux":{"enabled":true},"streamSettings":{"method":"xdrive","security":"tls","xdriveSettings":{"service":"google-drive","remoteFolder":"fixture-folder","secrets":["id","secret","refresh"]}}}`
	tests := []struct {
		name, before, after string
		accept              bool
	}{
		{name: "Google Drive", accept: true},
		{name: "legacy Google Drive spelling", before: `"google-drive"`, after: `"Google Drive"`, accept: true},
		{name: "local path", before: `"google-drive"`, after: `"local"`},
		{name: "custom HTTP template", before: `"google-drive"`, after: `"template"`},
		{name: "S3", before: `"google-drive"`, after: `"s3"`},
		{name: "path instead of folder ID", before: `"fixture-folder"`, after: `"../folder"`},
		{name: "missing OAuth value", before: `"refresh"`, after: `""`},
		{name: "storage on another transport", before: `"method":"xdrive"`, after: `"method":"raw"`},
		{name: "another protocol", before: `"vless"`, after: `"vmess"`},
		{name: "missing TLS", before: `"security":"tls"`, after: `"security":"none"`},
		{name: "front address", before: `"method":`, after: `"address":"custom.example","method":`},
		{name: "custom TLS trust", before: `"method":`, after: `"tlsSettings":{"allowInsecure":true},"method":`},
		{name: "nested XDRIVE settings", before: `"method":`, after: `"tlsSettings":{"alpn":[{"xdriveSettings":{"service":"local"}}]},"method":`},
		{name: "large storage tuning", before: `"remoteFolder":`, after: `"concurrency":100000,"remoteFolder":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := strings.Replace(profile, tt.before, tt.after, 1)
			var outbound map[string]any
			if err := json.Unmarshal([]byte(raw), &outbound); err != nil {
				t.Fatal(err)
			}
			if err := CheckXraySubscriptionOutbound(outbound); (err == nil) != tt.accept {
				t.Fatalf("accepted = %v, want %v (%v)", err == nil, tt.accept, err)
			}
		})
	}
}
