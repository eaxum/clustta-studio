package oidc_service

import (
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func openTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db := sqlx.MustOpen("sqlite3", ":memory:")
	db.MustExec(`
		CREATE TABLE auth_provider (
			id TEXT PRIMARY KEY, slug TEXT UNIQUE, display_name TEXT, issuer_url TEXT,
			client_id TEXT, encrypted_client_secret TEXT, scopes TEXT, enabled BOOLEAN,
			provisioning_mode TEXT, created_at INTEGER, updated_at INTEGER
		);
		CREATE TABLE studio_auth_policy (
			id INTEGER PRIMARY KEY, local_login_enabled BOOLEAN,
			registration_enabled BOOLEAN, default_provider_id TEXT
		);
		INSERT INTO studio_auth_policy VALUES (1, 1, 1, NULL);
	`)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestSaveProviderAndPublicDiscovery(t *testing.T) {
	db := openTestDB(t)
	provider, err := SaveProvider(db, Provider{
		Slug: "authentik", DisplayName: "Studio SSO", IssuerURL: "https://id.example.com",
		ClientID: "client", EncryptedClientSecret: "secret", Scopes: NormalizeScopes("email email profile"),
		Enabled: true, ProvisioningMode: ProvisioningInvitationOnly,
	})
	require.NoError(t, err)
	require.Equal(t, "openid email profile", provider.Scopes)

	publicProviders, err := ListPublicProviders(db)
	require.NoError(t, err)
	require.Equal(t, []PublicProvider{{ID: provider.ID, Slug: "authentik", DisplayName: "Studio SSO"}}, publicProviders)

	view := provider.View()
	require.True(t, view.HasClientSecret)
}

func TestSavePolicy(t *testing.T) {
	db := openTestDB(t)
	expected := PolicyView{LocalLoginEnabled: false, RegistrationEnabled: false, DefaultProviderID: "provider"}
	require.NoError(t, SavePolicy(db, expected))

	policy, err := GetPolicy(db)
	require.NoError(t, err)
	require.Equal(t, expected, policy.View())
}
