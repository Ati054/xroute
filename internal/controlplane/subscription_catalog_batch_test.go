package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/Ati054/xroute/internal/subscriptioncatalog"
)

func TestSubscriptionXrayWorkerExitClassification(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux process exit and signal behavior")
	}
	for _, test := range []struct {
		name, command   string
		invalidOutbound bool
	}{
		{"invalid outbound", "exit 23", true},
		{"worker interrupted", "kill -KILL $$", false},
		{"other worker error", "exit 1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "xray-fixture")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+test.command+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			worker := nativeRuntime{options: RuntimeOptions{XrayBinary: binary, RuleSetDir: root}}
			err := worker.validateXraySubscriptionBatch(context.Background(), root, []json.RawMessage{json.RawMessage(`{"protocol":"freedom"}`)})
			if err == nil || errors.Is(err, errInvalidSubscriptionOutbound) != test.invalidOutbound {
				t.Fatalf("validation returned %v, want invalid outbound = %v", err, test.invalidOutbound)
			}
		})
	}
}

func TestSubscriptionBatchKeepsIndependentOutboundsInOrder(t *testing.T) {
	batch := []stagedSubscriptionNode{
		{record: subscriptioncatalog.Record{ID: "first"}, outbound: json.RawMessage("1")},
		{record: subscriptioncatalog.Record{ID: "plain"}},
		{record: subscriptioncatalog.Record{ID: "rejected"}, outbound: json.RawMessage("2")},
		{record: subscriptioncatalog.Record{ID: "last"}, outbound: json.RawMessage("3")},
	}
	validate := func(outbounds []json.RawMessage) error {
		for _, outbound := range outbounds {
			if string(outbound) == "2" {
				return errInvalidSubscriptionOutbound
			}
		}
		return nil
	}
	budget := 8
	var accepted, rejected []string
	err := validateSubscriptionBatch(batch, &budget, validate, func(entry stagedSubscriptionNode) {
		accepted = append(accepted, entry.record.ID)
	}, func(entry stagedSubscriptionNode) {
		rejected = append(rejected, entry.record.ID)
	})
	if err != nil || !slices.Equal(accepted, []string{"first", "plain", "last"}) || !slices.Equal(rejected, []string{"rejected"}) {
		t.Fatalf("accepted %v, rejected %v, error %v", accepted, rejected, err)
	}
	budget = 0
	for _, issue := range []error{errInvalidSubscriptionOutbound, context.DeadlineExceeded, errors.New("Xray stopped")} {
		err := validateSubscriptionBatch(batch, &budget, func(_ []json.RawMessage) error { return issue },
			func(_ stagedSubscriptionNode) { t.Fatal("published an unvalidated record") },
			func(_ stagedSubscriptionNode) { t.Fatal("classified an unconfirmed record as invalid") })
		if !errors.Is(err, issue) {
			t.Fatalf("got %v, expected %v", err, issue)
		}
	}
}
