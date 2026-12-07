package runtimeconfig

import (
	"slices"
	"testing"
)

func TestImportedSubscriptionGroupCandidatesStayWithinMembership(t *testing.T) {
	const providerID = "0123456789abcdef01234567"
	items := func(mode string) []map[string]any {
		metadata := []any{map[string]any{"id": providerID, "mode": mode}}
		return []map[string]any{
			{"id": "one", "selection_key": "0000000000000001", "provider_groups": metadata},
			{"id": "two", "selection_key": "0000000000000002", "provider_groups": metadata},
			{"id": "outside", "selection_key": "0000000000000003"},
		}
	}
	for _, test := range []struct {
		name, mode, selection string
		want                  []string
	}{
		{"manual", "selector", "0000000000000002", []string{"two"}},
		{"unavailable-manual", "selector", "0000000000000003", nil},
		{"automatic", "urltest", "", []string{"one", "two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			group := map[string]any{"id": "imported", "provider_group_id": providerID, "provider_mode": test.mode, "provider_member": test.selection}
			policy := map[string]any{"id": "route", "selection_order": []any{"group:imported"}, "node_groups": []any{group}}
			var candidates []string
			for _, group := range policyCandidateGroups(policy, items(test.mode)) {
				candidates = append(candidates, group.Members...)
			}
			if !slices.Equal(candidates, test.want) {
				t.Fatalf("candidates %v, want %v", candidates, test.want)
			}
		})
	}
}
