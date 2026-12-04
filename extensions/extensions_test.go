package extensions

import (
	"context"
	"net/http"
	"testing"
)

func TestCommunityExtensionHasNoEnterpriseCapabilities(t *testing.T) {
	extension := Community()
	if err := extension.Initialize(context.Background(), Environment{}); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	extension.RegisterRoutes(http.NewServeMux())

	snapshot := extension.Snapshot()
	if snapshot.Edition != EditionCommunity {
		t.Fatalf("edition = %q, want %q", snapshot.Edition, EditionCommunity)
	}
	if snapshot.LicenceStatus != LicenceNotRequired {
		t.Fatalf("licence status = %q, want %q", snapshot.LicenceStatus, LicenceNotRequired)
	}
	if len(snapshot.Features) != 0 {
		t.Fatalf("features = %v, want none", snapshot.Features)
	}
	if extension.Enabled(FeatureAuditLog) {
		t.Fatal("community extension enabled audit_log")
	}
}

func TestNormalizeSnapshotReturnsUniqueSortedFeatures(t *testing.T) {
	snapshot := NormalizeSnapshot(Snapshot{
		Features: []Feature{FeatureWebDashboard, "", FeatureAuditLog, FeatureWebDashboard},
	})

	want := []Feature{FeatureAuditLog, FeatureWebDashboard}
	if len(snapshot.Features) != len(want) {
		t.Fatalf("features = %v, want %v", snapshot.Features, want)
	}
	for index := range want {
		if snapshot.Features[index] != want[index] {
			t.Fatalf("features = %v, want %v", snapshot.Features, want)
		}
	}
}
