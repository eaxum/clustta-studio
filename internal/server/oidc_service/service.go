package oidc_service

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const (
	ProvisioningInvitationOnly = "invitation_only"
	ProvisioningJustInTime     = "just_in_time"
)

type Provider struct {
	ID                    string `db:"id" json:"id"`
	Slug                  string `db:"slug" json:"slug"`
	DisplayName           string `db:"display_name" json:"display_name"`
	IssuerURL             string `db:"issuer_url" json:"issuer_url"`
	ClientID              string `db:"client_id" json:"client_id"`
	EncryptedClientSecret string `db:"encrypted_client_secret" json:"-"`
	Scopes                string `db:"scopes" json:"scopes"`
	Enabled               bool   `db:"enabled" json:"enabled"`
	ProvisioningMode      string `db:"provisioning_mode" json:"provisioning_mode"`
	CreatedAt             int64  `db:"created_at" json:"created_at"`
	UpdatedAt             int64  `db:"updated_at" json:"updated_at"`
}

type ProviderView struct {
	ID               string `json:"id"`
	Slug             string `json:"slug"`
	DisplayName      string `json:"display_name"`
	IssuerURL        string `json:"issuer_url"`
	ClientID         string `json:"client_id"`
	Scopes           string `json:"scopes"`
	Enabled          bool   `json:"enabled"`
	ProvisioningMode string `json:"provisioning_mode"`
	HasClientSecret  bool   `json:"has_client_secret"`
}

type PublicProvider struct {
	ID          string `db:"id" json:"id"`
	Slug        string `db:"slug" json:"slug"`
	DisplayName string `db:"display_name" json:"display_name"`
}

type Policy struct {
	LocalLoginEnabled   bool           `db:"local_login_enabled" json:"local_login_enabled"`
	RegistrationEnabled bool           `db:"registration_enabled" json:"registration_enabled"`
	DefaultProviderID   sql.NullString `db:"default_provider_id" json:"-"`
}

type PolicyView struct {
	LocalLoginEnabled   bool   `json:"local_login_enabled"`
	RegistrationEnabled bool   `json:"registration_enabled"`
	DefaultProviderID   string `json:"default_provider_id"`
}

func (provider Provider) View() ProviderView {
	return ProviderView{
		ID: provider.ID, Slug: provider.Slug, DisplayName: provider.DisplayName,
		IssuerURL: provider.IssuerURL, ClientID: provider.ClientID, Scopes: provider.Scopes,
		Enabled: provider.Enabled, ProvisioningMode: provider.ProvisioningMode,
		HasClientSecret: provider.EncryptedClientSecret != "",
	}
}

func (policy Policy) View() PolicyView {
	return PolicyView{
		LocalLoginEnabled:   policy.LocalLoginEnabled,
		RegistrationEnabled: policy.RegistrationEnabled,
		DefaultProviderID:   policy.DefaultProviderID.String,
	}
}

func ListProviders(db sqlx.Queryer) ([]Provider, error) {
	providers := []Provider{}
	err := sqlx.Select(db, &providers, `SELECT * FROM auth_provider ORDER BY display_name COLLATE NOCASE`)
	return providers, err
}

func ListPublicProviders(db sqlx.Queryer) ([]PublicProvider, error) {
	providers := []PublicProvider{}
	err := sqlx.Select(db, &providers, `SELECT id, slug, display_name FROM auth_provider WHERE enabled = 1 ORDER BY display_name COLLATE NOCASE`)
	return providers, err
}

func GetProviderBySlug(db sqlx.Queryer, slug string) (Provider, error) {
	var provider Provider
	err := sqlx.Get(db, &provider, `SELECT * FROM auth_provider WHERE slug = ?`, slug)
	return provider, err
}

func GetProvider(db sqlx.Queryer, id string) (Provider, error) {
	var provider Provider
	err := sqlx.Get(db, &provider, `SELECT * FROM auth_provider WHERE id = ?`, id)
	return provider, err
}

func SaveProvider(db sqlx.Ext, provider Provider) (Provider, error) {
	now := time.Now().Unix()
	if provider.ID == "" {
		provider.ID = uuid.NewString()
		provider.CreatedAt = now
	}
	provider.UpdatedAt = now
	_, err := db.Exec(`INSERT INTO auth_provider
		(id, slug, display_name, issuer_url, client_id, encrypted_client_secret, scopes, enabled, provisioning_mode, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET slug = excluded.slug, display_name = excluded.display_name,
		issuer_url = excluded.issuer_url, client_id = excluded.client_id,
		encrypted_client_secret = excluded.encrypted_client_secret, scopes = excluded.scopes,
		enabled = excluded.enabled, provisioning_mode = excluded.provisioning_mode, updated_at = excluded.updated_at`,
		provider.ID, provider.Slug, provider.DisplayName, provider.IssuerURL, provider.ClientID,
		provider.EncryptedClientSecret, provider.Scopes, provider.Enabled, provider.ProvisioningMode,
		provider.CreatedAt, provider.UpdatedAt)
	return provider, err
}

func DeleteProvider(db sqlx.Ext, id string) error {
	_, err := db.Exec(`DELETE FROM auth_provider WHERE id = ?`, id)
	return err
}

func GetPolicy(db sqlx.Queryer) (Policy, error) {
	var policy Policy
	err := sqlx.Get(db, &policy, `SELECT local_login_enabled, registration_enabled, default_provider_id FROM studio_auth_policy WHERE id = 1`)
	return policy, err
}

func SavePolicy(db sqlx.Ext, policy PolicyView) error {
	var defaultID any
	if policy.DefaultProviderID != "" {
		defaultID = policy.DefaultProviderID
	}
	_, err := db.Exec(`UPDATE studio_auth_policy SET local_login_enabled = ?, registration_enabled = ?, default_provider_id = ? WHERE id = 1`,
		policy.LocalLoginEnabled, policy.RegistrationEnabled, defaultID)
	return err
}

func EnabledProviderCount(db sqlx.Queryer, excludingID string) (int, error) {
	var count int
	err := sqlx.Get(db, &count, `SELECT COUNT(*) FROM auth_provider WHERE enabled = 1 AND id != ?`, excludingID)
	return count, err
}

func NormalizeScopes(scopes string) string {
	values := strings.Fields(scopes)
	seen := map[string]bool{}
	result := make([]string, 0, len(values)+1)
	for _, scope := range append([]string{"openid"}, values...) {
		if !seen[scope] {
			result = append(result, scope)
			seen[scope] = true
		}
	}
	return strings.Join(result, " ")
}

func ValidateProvisioningMode(mode string) error {
	if mode != ProvisioningInvitationOnly && mode != ProvisioningJustInTime {
		return fmt.Errorf("invalid provisioning mode")
	}
	return nil
}
