package extensions

import (
	"context"
	"net/http"
	"sort"
)

// Edition identifies the server distribution.
type Edition string

const (
	EditionCommunity  Edition = "community"
	EditionEnterprise Edition = "enterprise"
)

// Feature identifies an optional server capability.
type Feature string

const (
	FeatureAuditLog      Feature = "audit_log"
	FeatureEnforced2FA   Feature = "enforced_2fa"
	FeatureEnterpriseSSO Feature = "enterprise_sso"
	FeatureShareLink     Feature = "share_link"
	FeatureWebDashboard  Feature = "web_dashboard"
)

// LicenceStatus describes the current Enterprise licence state.
type LicenceStatus string

const (
	LicenceNotRequired LicenceStatus = "not_required"
	LicenceMissing     LicenceStatus = "missing"
	LicenceActive      LicenceStatus = "active"
	LicenceGrace       LicenceStatus = "grace"
	LicenceInvalid     LicenceStatus = "invalid"
	LicenceExpired     LicenceStatus = "expired"
)

// Environment contains stable server values available during initialization.
type Environment struct {
	InstallationID string
	DataDir        string
	ProjectsDir    string
	ServerType     string
}

// Snapshot is the public capability state exposed to clients.
type Snapshot struct {
	Edition       Edition       `json:"edition"`
	Features      []Feature     `json:"features"`
	LicenceStatus LicenceStatus `json:"licence_status"`
}

// Extension adds edition-specific behavior without changing the community host.
type Extension interface {
	Initialize(context.Context, Environment) error
	RegisterRoutes(*http.ServeMux)
	Snapshot() Snapshot
	Enabled(Feature) bool
}

type communityExtension struct{}

// Community returns the no-op extension used by public Studio builds.
func Community() Extension {
	return communityExtension{}
}

func (communityExtension) Initialize(context.Context, Environment) error {
	return nil
}

func (communityExtension) RegisterRoutes(*http.ServeMux) {}

func (communityExtension) Snapshot() Snapshot {
	return Snapshot{
		Edition:       EditionCommunity,
		Features:      []Feature{},
		LicenceStatus: LicenceNotRequired,
	}
}

func (communityExtension) Enabled(Feature) bool {
	return false
}

// NormalizeSnapshot removes invalid features and returns stable ordering.
func NormalizeSnapshot(snapshot Snapshot) Snapshot {
	seen := make(map[Feature]struct{}, len(snapshot.Features))
	features := make([]Feature, 0, len(snapshot.Features))
	for _, feature := range snapshot.Features {
		if feature == "" {
			continue
		}
		if _, exists := seen[feature]; exists {
			continue
		}
		seen[feature] = struct{}{}
		features = append(features, feature)
	}
	sort.Slice(features, func(left, right int) bool {
		return features[left] < features[right]
	})
	snapshot.Features = features
	return snapshot
}
