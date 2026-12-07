package controlplane

import "testing"

func TestSubscriptionLocationOverridesUsePublicCatalogKey(t *testing.T) {
	source := map[string]any{"id": "test-provider"}
	node := map[string]any{
		"id": "node", "protocol": "vless", "selection_identity": "stable-node",
		"tls": map[string]any{"reality": map[string]any{"enabled": true}}, "city": "Original",
	}
	public := func() map[string]any {
		t.Helper()
		return subscriptionNodeMetadata(source, []any{node})[0].(map[string]any)
	}
	meta := public()
	key := subscriptionText(meta["location_key"])
	if key != scopedSubscriptionLocation("test-provider", "stable-node", "reality") ||
		meta["provider_location_key"] != "" || meta["legacy_location_key"] != "" {
		t.Fatal("native source produced an invalid public location key")
	}
	overrides := map[string]any{key: map[string]any{"city": "Edited"}}
	source["location_overrides"] = overrides
	if meta = public(); meta["city"] != "Edited" || meta["city_source"] != "manual" {
		t.Fatal("city saved under the public key was not visible on reload")
	}

	node["location_key"] = "provider-endpoint"
	for _, fallback := range []string{
		scopedSubscriptionLocation("test-provider", "provider-endpoint", "reality"),
		scopedSubscriptionLocation("test-provider", "provider-endpoint", "vless"),
		"provider-endpoint",
	} {
		overrides[fallback] = map[string]any{"city": "Legacy"}
		if public()["city"] != "Edited" {
			t.Fatal("legacy key overrode the current selection")
		}
		delete(overrides, key)
		if public()["city"] != "Legacy" {
			t.Fatal("previously configured location override was lost")
		}
		delete(overrides, fallback)
		overrides[key] = map[string]any{"city": "Edited"}
	}
}
