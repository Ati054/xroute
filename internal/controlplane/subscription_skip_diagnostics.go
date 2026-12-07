package controlplane

import (
	"errors"

	"github.com/Ati054/xroute/internal/runtimeconfig"
)

type subscriptionRealityFields struct{ key, shortID bool }

func (subscriptionRealityFields) Error() string { return errInvalidXraySubscriptionReality.Error() }
func (subscriptionRealityFields) Unwrap() error { return errInvalidXraySubscriptionReality }

type subscriptionSkipReasons struct {
	RealityKey int `json:"reality_key,omitempty"`
	RealityID  int `json:"reality_short_id,omitempty"`
	Transport  int `json:"unsupported_transport,omitempty"`
	Dependency int `json:"outbound_dependency,omitempty"`
}

func (stats *subscriptionWalkStats) skipNode(err error) {
	stats.SkippedNodes++
	var reality subscriptionRealityFields
	switch {
	case errors.As(err, &reality):
		stats.InvalidXrayReality++
		if reality.key {
			stats.SkipReasons.RealityKey++
		}
		if reality.shortID {
			stats.SkipReasons.RealityID++
		}
	case errors.Is(err, runtimeconfig.ErrXraySubscriptionTransport):
		stats.SkipReasons.Transport++
	case errors.Is(err, runtimeconfig.ErrXraySubscriptionDependency):
		stats.SkipReasons.Dependency++
	}
}

func (stats subscriptionWalkStats) addSkipDiagnostics(details map[string]any) {
	details["skipped_nodes"] = stats.SkippedNodes
	details["invalid_xray_reality"] = stats.InvalidXrayReality
	if stats.SkipReasons != (subscriptionSkipReasons{}) {
		details["skip_reasons"] = stats.SkipReasons
	}
}

type subscriptionImportRejection struct {
	err   error
	stats subscriptionWalkStats
}

func (failure subscriptionImportRejection) Error() string { return failure.err.Error() }
func (failure subscriptionImportRejection) Unwrap() error { return failure.err }

func addSubscriptionFailureDiagnostics(details map[string]any, err error) {
	var failure subscriptionImportRejection
	if errors.As(err, &failure) {
		failure.stats.addSkipDiagnostics(details)
	}
}

func copySubscriptionResultDiagnostics(details, result map[string]any) {
	for _, key := range []string{"nodes", "skipped_nodes", "invalid_xray_reality", "skip_reasons"} {
		if value, ok := result[key]; ok {
			details[key] = value
		}
	}
}
