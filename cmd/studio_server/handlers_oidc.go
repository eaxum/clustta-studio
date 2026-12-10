package main

import (
	"clustta/extensions"
	"clustta/internal/cryptoutil"
	"clustta/internal/server/api_token_service"
	"clustta/internal/server/oidc_service"
	"clustta/internal/server/user_service"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"golang.org/x/oauth2"
)

const oidcStateLifetime = 10 * time.Minute

type oidcState struct {
	ProviderID   string
	ClientState  string
	RedirectPort string
	Nonce        string
	Verifier     string
	ExpiresAt    time.Time
}

type oidcClaims struct {
	Issuer        string `json:"iss"`
	Subject       string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	GivenName     string `json:"given_name"`
	FamilyName    string `json:"family_name"`
	Name          string `json:"name"`
	Nonce         string `json:"nonce"`
}

type oidcUser struct {
	Id        string `db:"id"`
	FirstName string `db:"first_name"`
	LastName  string `db:"last_name"`
	UserName  string `db:"username"`
	Email     string `db:"email"`
}

var oidcStates = struct {
	sync.Mutex
	values map[string]oidcState
}{values: map[string]oidcState{}}

var usernamePattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
var providerSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func GetStudioAuthHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage authentication"); !ok {
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not open authentication settings", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	providers, err := oidc_service.ListProviders(db)
	if err != nil {
		SendErrorResponse(w, "Could not load authentication providers", http.StatusInternalServerError)
		return
	}
	policy, err := oidc_service.GetPolicy(db)
	if err != nil {
		SendErrorResponse(w, "Could not load authentication policy", http.StatusInternalServerError)
		return
	}
	views := make([]oidc_service.ProviderView, 0, len(providers))
	for _, provider := range providers {
		views = append(views, provider.View())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"providers":                  views,
		"policy":                     policy.View(),
		"multiple_providers_allowed": studioExtension.Enabled(extensions.FeatureEnterpriseSSO),
	})
}

func SaveStudioAuthPolicyHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage authentication"); !ok {
		return
	}
	var policy oidc_service.PolicyView
	if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not save authentication policy", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	if policy.DefaultProviderID != "" {
		provider, err := oidc_service.GetProvider(db, policy.DefaultProviderID)
		if err != nil || !provider.Enabled {
			SendErrorResponse(w, "Default provider must be enabled", http.StatusBadRequest)
			return
		}
	}
	if !policy.LocalLoginEnabled && policy.DefaultProviderID == "" {
		SendErrorResponse(w, "Select a default provider before disabling local login", http.StatusBadRequest)
		return
	}
	if !policy.LocalLoginEnabled {
		policy.RegistrationEnabled = false
	}
	if err := oidc_service.SavePolicy(db, policy); err != nil {
		SendErrorResponse(w, "Could not save authentication policy", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func CreateAuthProviderHandler(w http.ResponseWriter, r *http.Request) {
	saveAuthProvider(w, r, "")
}

func UpdateAuthProviderHandler(w http.ResponseWriter, r *http.Request) {
	saveAuthProvider(w, r, r.PathValue("provider_id"))
}

func saveAuthProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage authentication"); !ok {
		return
	}
	var payload struct {
		Slug             string `json:"slug"`
		DisplayName      string `json:"display_name"`
		IssuerURL        string `json:"issuer_url"`
		ClientID         string `json:"client_id"`
		ClientSecret     string `json:"client_secret"`
		Scopes           string `json:"scopes"`
		Enabled          bool   `json:"enabled"`
		ProvisioningMode string `json:"provisioning_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	payload.Slug = strings.ToLower(strings.TrimSpace(payload.Slug))
	payload.DisplayName = strings.TrimSpace(payload.DisplayName)
	payload.IssuerURL = strings.TrimRight(strings.TrimSpace(payload.IssuerURL), "/")
	payload.ClientID = strings.TrimSpace(payload.ClientID)
	if payload.Slug == "" || payload.DisplayName == "" || payload.IssuerURL == "" || payload.ClientID == "" {
		SendErrorResponse(w, "Slug, display name, issuer URL, and client ID are required", http.StatusBadRequest)
		return
	}
	if !providerSlugPattern.MatchString(payload.Slug) {
		SendErrorResponse(w, "Slug may only contain lowercase letters, numbers, '.', '_', and '-'", http.StatusBadRequest)
		return
	}
	issuerURL, err := url.ParseRequestURI(payload.IssuerURL)
	if err != nil || issuerURL.Host == "" || (issuerURL.Scheme != "http" && issuerURL.Scheme != "https") {
		SendErrorResponse(w, "Issuer URL is invalid", http.StatusBadRequest)
		return
	}
	if payload.ProvisioningMode == "" {
		payload.ProvisioningMode = oidc_service.ProvisioningInvitationOnly
	}
	if err := oidc_service.ValidateProvisioningMode(payload.ProvisioningMode); err != nil {
		SendErrorResponse(w, err.Error(), http.StatusBadRequest)
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not save provider", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	provider := oidc_service.Provider{ID: providerID}
	if providerID != "" {
		provider, err = oidc_service.GetProvider(db, providerID)
		if err != nil {
			SendErrorResponse(w, "Provider not found", http.StatusNotFound)
			return
		}
	}
	if payload.Enabled && !provider.Enabled && !studioExtension.Enabled(extensions.FeatureEnterpriseSSO) {
		count, countErr := oidc_service.EnabledProviderCount(db, providerID)
		if countErr != nil || count > 0 {
			SendErrorResponse(w, "Multiple enabled providers require enterprise SSO", http.StatusForbidden)
			return
		}
	}
	policy, _ := oidc_service.GetPolicy(db)
	if provider.Enabled && !payload.Enabled && policy.DefaultProviderID.String == provider.ID {
		if !clearDefaultProvider(w, db, policy, provider.ID) {
			return
		}
	}
	provider.Slug = payload.Slug
	provider.DisplayName = payload.DisplayName
	provider.IssuerURL = payload.IssuerURL
	provider.ClientID = payload.ClientID
	provider.Scopes = oidc_service.NormalizeScopes(payload.Scopes)
	provider.Enabled = payload.Enabled
	provider.ProvisioningMode = payload.ProvisioningMode
	if payload.ClientSecret != "" {
		key, keyErr := cryptoutil.DecodeKey(CONFIG.AuthSecretKey)
		if keyErr != nil {
			SendErrorResponse(w, "Authentication secret key is invalid", http.StatusInternalServerError)
			return
		}
		provider.EncryptedClientSecret, err = cryptoutil.Encrypt(key, []byte(payload.ClientSecret))
		if err != nil {
			SendErrorResponse(w, "Could not encrypt client secret", http.StatusInternalServerError)
			return
		}
	}
	if provider.EncryptedClientSecret == "" {
		SendErrorResponse(w, "Client secret is required", http.StatusBadRequest)
		return
	}
	provider, err = oidc_service.SaveProvider(db, provider)
	if err != nil {
		SendErrorResponse(w, "Could not save provider", http.StatusBadRequest)
		return
	}
	policy, _ = oidc_service.GetPolicy(db)
	if provider.Enabled && !policy.DefaultProviderID.Valid {
		view := policy.View()
		view.DefaultProviderID = provider.ID
		if err := oidc_service.SavePolicy(db, view); err != nil {
			SendErrorResponse(w, "Provider was saved but could not be set as default", http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, http.StatusOK, provider.View())
}

func DeleteAuthProviderHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage authentication"); !ok {
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not delete provider", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	var identityCount int
	if err := db.Get(&identityCount, `SELECT COUNT(*) FROM external_identity WHERE provider_id = ?`, r.PathValue("provider_id")); err != nil {
		SendErrorResponse(w, "Could not inspect provider identities", http.StatusInternalServerError)
		return
	}
	if identityCount > 0 {
		SendErrorResponse(w, "Disable this provider instead because it has linked identities", http.StatusBadRequest)
		return
	}
	policy, _ := oidc_service.GetPolicy(db)
	if policy.DefaultProviderID.String == r.PathValue("provider_id") {
		if !clearDefaultProvider(w, db, policy, r.PathValue("provider_id")) {
			return
		}
	}
	if err := oidc_service.DeleteProvider(db, r.PathValue("provider_id")); err != nil {
		SendErrorResponse(w, "Could not delete provider", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func TestAuthProviderHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage authentication"); !ok {
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not test provider", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	provider, err := oidc_service.GetProvider(db, r.PathValue("provider_id"))
	if err == nil {
		_, err = oidc.NewProvider(r.Context(), provider.IssuerURL)
	}
	if err != nil {
		SendErrorResponse(w, fmt.Sprintf("Provider discovery failed: %v", err), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"valid": true})
}

func StartOIDCLoginHandler(w http.ResponseWriter, r *http.Request) {
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not start sign in", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	provider, err := oidc_service.GetProviderBySlug(db, r.PathValue("provider"))
	if err != nil || !provider.Enabled || !authenticationProviderAvailable(db, provider.ID) {
		SendErrorResponse(w, "Authentication provider not found", http.StatusNotFound)
		return
	}
	clientState := r.URL.Query().Get("state")
	redirectPort := r.URL.Query().Get("redirect_port")
	if clientState == "" || redirectPort == "" {
		SendErrorResponse(w, "state and redirect_port are required", http.StatusBadRequest)
		return
	}
	port, err := strconv.Atoi(redirectPort)
	if err != nil || port < 1 || port > 65535 {
		SendErrorResponse(w, "redirect_port is invalid", http.StatusBadRequest)
		return
	}
	discovery, err := oidc.NewProvider(r.Context(), provider.IssuerURL)
	if err != nil {
		SendErrorResponse(w, "Provider discovery failed", http.StatusBadGateway)
		return
	}
	secret, err := decryptProviderSecret(provider)
	if err != nil {
		SendErrorResponse(w, "Provider configuration is invalid", http.StatusInternalServerError)
		return
	}
	state, err := randomHex(32)
	if err != nil {
		SendErrorResponse(w, "Could not create login state", http.StatusInternalServerError)
		return
	}
	nonce, err := randomHex(32)
	if err != nil {
		SendErrorResponse(w, "Could not create login nonce", http.StatusInternalServerError)
		return
	}
	verifier := oauth2.GenerateVerifier()
	oidcStates.Lock()
	for key, pendingState := range oidcStates.values {
		if time.Now().After(pendingState.ExpiresAt) {
			delete(oidcStates.values, key)
		}
	}
	oidcStates.values[state] = oidcState{
		ProviderID: provider.ID, ClientState: clientState, RedirectPort: redirectPort,
		Nonce: nonce, Verifier: verifier, ExpiresAt: time.Now().Add(oidcStateLifetime),
	}
	oidcStates.Unlock()
	config := oauthConfig(provider, secret, discovery, oidcCallbackURL(r, provider.Slug))
	http.Redirect(w, r, config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

func OIDCCallbackHandler(w http.ResponseWriter, r *http.Request) {
	stateKey := r.URL.Query().Get("state")
	oidcStates.Lock()
	state, exists := oidcStates.values[stateKey]
	delete(oidcStates.values, stateKey)
	oidcStates.Unlock()
	if !exists || time.Now().After(state.ExpiresAt) {
		SendErrorResponse(w, "OIDC state is invalid or expired", http.StatusBadRequest)
		return
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Could not complete sign in", http.StatusInternalServerError)
		return
	}
	defer db.Close()
	provider, err := oidc_service.GetProvider(db, state.ProviderID)
	if err != nil || provider.Slug != r.PathValue("provider") || !provider.Enabled || !authenticationProviderAvailable(db, provider.ID) {
		SendErrorResponse(w, "Authentication provider is unavailable", http.StatusBadRequest)
		return
	}
	discovery, err := oidc.NewProvider(r.Context(), provider.IssuerURL)
	if err != nil {
		SendErrorResponse(w, "Provider discovery failed", http.StatusBadGateway)
		return
	}
	secret, err := decryptProviderSecret(provider)
	if err != nil {
		SendErrorResponse(w, "Provider configuration is invalid", http.StatusInternalServerError)
		return
	}
	config := oauthConfig(provider, secret, discovery, oidcCallbackURL(r, provider.Slug))
	token, err := config.Exchange(r.Context(), r.URL.Query().Get("code"), oauth2.VerifierOption(state.Verifier))
	if err != nil {
		SendErrorResponse(w, "Authorization code exchange failed", http.StatusUnauthorized)
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		SendErrorResponse(w, "Provider did not return an ID token", http.StatusUnauthorized)
		return
	}
	idToken, err := discovery.Verifier(&oidc.Config{ClientID: provider.ClientID}).Verify(r.Context(), rawIDToken)
	if err != nil {
		SendErrorResponse(w, "ID token verification failed", http.StatusUnauthorized)
		return
	}
	var claims oidcClaims
	if err := idToken.Claims(&claims); err != nil || claims.Nonce != state.Nonce || claims.Subject == "" {
		SendErrorResponse(w, "ID token claims are invalid", http.StatusUnauthorized)
		return
	}
	if !claims.EmailVerified || strings.TrimSpace(claims.Email) == "" {
		SendErrorResponse(w, "A verified email address is required", http.StatusUnauthorized)
		return
	}
	user, err := resolveOIDCUser(db, provider, claims)
	if err != nil {
		SendErrorResponse(w, err.Error(), http.StatusForbidden)
		return
	}
	apiToken, err := api_token_service.CreateToken(db, user.Id)
	if err != nil {
		SendErrorResponse(w, "Could not create login token", http.StatusInternalServerError)
		return
	}
	userInfo := UserInfo{Id: user.Id, FirstName: user.FirstName, LastName: user.LastName, Username: user.UserName, Email: user.Email}
	userJSON, _ := json.Marshal(userInfo)
	query := url.Values{
		"state": []string{state.ClientState}, "session_id": []string{apiToken},
		"user": []string{base64.URLEncoding.EncodeToString(userJSON)},
	}
	http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%s/sso/callback?%s", state.RedirectPort, query.Encode()), http.StatusFound)
}

func resolveOIDCUser(db *sqlx.DB, provider oidc_service.Provider, claims oidcClaims) (user oidcUser, err error) {
	tx, err := db.Beginx()
	if err != nil {
		return user, err
	}
	defer tx.Rollback()
	err = tx.Get(&user, `SELECT u.id, u.first_name, u.last_name, u.username, u.email
		FROM external_identity i JOIN user u ON u.id = i.user_id
		WHERE i.issuer = ? AND i.subject = ? AND u.active = 1 AND u.is_deleted = 0`, claims.Issuer, claims.Subject)
	if err == nil {
		_, err = tx.Exec(`UPDATE external_identity SET email = ?, last_login_at = ? WHERE issuer = ? AND subject = ?`, claims.Email, time.Now().Unix(), claims.Issuer, claims.Subject)
		if err == nil {
			err = tx.Commit()
		}
		return user, err
	}
	if err != sql.ErrNoRows {
		return user, err
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	err = tx.Get(&user, `SELECT id, first_name, last_name, username, email FROM user WHERE LOWER(email) = ? AND active = 1 AND is_deleted = 0`, email)
	if err == sql.ErrNoRows {
		var inactiveCount int
		if countErr := tx.Get(&inactiveCount, `SELECT COUNT(*) FROM user WHERE LOWER(email) = ? AND (active = 0 OR is_deleted = 1)`, email); countErr == nil && inactiveCount > 0 {
			return user, fmt.Errorf("your account has been disabled by an administrator")
		}

		var roleID string
		var inviteID string
		if provider.ProvisioningMode == oidc_service.ProvisioningInvitationOnly {
			var inv struct {
				ID        string `db:"id"`
				RoleID    string `db:"role_id"`
				ExpiresAt int64  `db:"expires_at"`
			}
			invErr := tx.Get(&inv, `
				SELECT id, role_id, expires_at
				FROM studio_invitation
				WHERE LOWER(email) = ? AND accepted_at IS NULL AND revoked_at IS NULL
				ORDER BY created_at DESC LIMIT 1
			`, email)
			if invErr != nil || time.Now().Unix() > inv.ExpiresAt {
				return user, fmt.Errorf("an administrator must create or invite your account before you can sign in")
			}
			inviteID = inv.ID
			roleID = inv.RoleID
		} else {
			var roleErr error
			roleID, roleErr = getRoleID(tx, "user")
			if roleErr != nil {
				return user, roleErr
			}
		}

		firstName, lastName := oidcNames(claims)
		username := availableUsername(tx, email)
		generatedPassword, passwordErr := randomHex(32)
		if passwordErr != nil {
			return user, passwordErr
		}
		created, createErr := user_service.CreateUser(tx, "", firstName, lastName, username, email, generatedPassword)
		if createErr != nil {
			return user, createErr
		}
		if _, err = tx.Exec(`UPDATE user SET has_local_password = 0, active = 1, role_id = ? WHERE id = ?`, roleID, created.Id); err != nil {
			return user, err
		}
		if inviteID != "" {
			if _, err = tx.Exec(`UPDATE studio_invitation SET accepted_at = ? WHERE id = ?`, time.Now().Unix(), inviteID); err != nil {
				return user, err
			}
		}
		user.Id, user.FirstName, user.LastName = created.Id, created.FirstName, created.LastName
		user.UserName, user.Email = created.UserName, created.Email
	} else if err != nil {
		return user, err
	}
	_, err = tx.Exec(`INSERT INTO external_identity (id, provider_id, issuer, subject, user_id, email, created_at, last_login_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), provider.ID, claims.Issuer, claims.Subject, user.Id, strings.ToLower(claims.Email), time.Now().Unix(), time.Now().Unix())
	if err != nil {
		return user, err
	}
	err = tx.Commit()
	return user, err
}

func getRoleID(tx *sqlx.Tx, name string) (string, error) {
	var id string
	err := tx.Get(&id, `SELECT id FROM role WHERE name = ?`, name)
	return id, err
}

func availableUsername(tx *sqlx.Tx, email string) string {
	base := usernamePattern.ReplaceAllString(strings.Split(email, "@")[0], "-")
	base = strings.Trim(base, "-._")
	if base == "" {
		base = "user"
	}
	for suffix := 0; ; suffix++ {
		candidate := base
		if suffix > 0 {
			candidate = fmt.Sprintf("%s-%d", base, suffix)
		}
		var count int
		_ = tx.Get(&count, `SELECT COUNT(*) FROM user WHERE username = ?`, candidate)
		if count == 0 {
			return candidate
		}
	}
}

func oidcNames(claims oidcClaims) (string, string) {
	firstName, lastName := strings.TrimSpace(claims.GivenName), strings.TrimSpace(claims.FamilyName)
	if firstName == "" {
		parts := strings.Fields(claims.Name)
		if len(parts) > 0 {
			firstName = parts[0]
			lastName = strings.Join(parts[1:], " ")
		}
	}
	if firstName == "" {
		firstName = "Studio"
	}
	if lastName == "" {
		lastName = "User"
	}
	return firstName, lastName
}

func decryptProviderSecret(provider oidc_service.Provider) (string, error) {
	key, err := cryptoutil.DecodeKey(CONFIG.AuthSecretKey)
	if err != nil {
		return "", err
	}
	secret, err := cryptoutil.Decrypt(key, provider.EncryptedClientSecret)
	return string(secret), err
}

func oauthConfig(provider oidc_service.Provider, secret string, discovery *oidc.Provider, redirectURL string) oauth2.Config {
	return oauth2.Config{
		ClientID: provider.ClientID, ClientSecret: secret, Endpoint: discovery.Endpoint(),
		RedirectURL: redirectURL, Scopes: strings.Fields(provider.Scopes),
	}
}

func oidcCallbackURL(r *http.Request, slug string) string {
	base := strings.TrimRight(CONFIG.ServerURL, "/")
	if base == "" {
		scheme := r.Header.Get("X-Forwarded-Proto")
		if scheme == "" {
			scheme = "http"
		}
		base = scheme + "://" + r.Host
	}
	return base + "/auth/sso/" + url.PathEscape(slug) + "/callback"
}

func randomHex(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func authenticationPolicyAllows(registration bool) bool {
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		return false
	}
	defer db.Close()
	policy, err := oidc_service.GetPolicy(db)
	if err != nil {
		return false
	}
	if registration {
		return policy.RegistrationEnabled && policy.LocalLoginEnabled
	}
	return policy.LocalLoginEnabled
}

func authenticationProviderAvailable(db *sqlx.DB, providerID string) bool {
	if studioExtension.Enabled(extensions.FeatureEnterpriseSSO) {
		return true
	}
	policy, err := oidc_service.GetPolicy(db)
	if err != nil {
		return false
	}
	if policy.DefaultProviderID.Valid {
		return policy.DefaultProviderID.String == providerID
	}
	var firstEnabledID string
	err = db.Get(&firstEnabledID, `SELECT id FROM auth_provider WHERE enabled = 1 ORDER BY created_at LIMIT 1`)
	return err == nil && firstEnabledID == providerID
}

func clearDefaultProvider(w http.ResponseWriter, db *sqlx.DB, policy oidc_service.Policy, providerID string) bool {
	count, err := oidc_service.EnabledProviderCount(db, providerID)
	if err != nil {
		SendErrorResponse(w, "Could not update the default provider", http.StatusInternalServerError)
		return false
	}
	if count > 0 || !policy.LocalLoginEnabled {
		SendErrorResponse(w, "Select another default provider before disabling or deleting this provider", http.StatusBadRequest)
		return false
	}
	view := policy.View()
	view.DefaultProviderID = ""
	if err := oidc_service.SavePolicy(db, view); err != nil {
		SendErrorResponse(w, "Could not update the default provider", http.StatusInternalServerError)
		return false
	}
	return true
}
