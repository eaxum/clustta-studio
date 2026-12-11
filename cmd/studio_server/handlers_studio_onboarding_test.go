package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clustta/internal/cryptoutil"
	"clustta/internal/email_service"
	"clustta/internal/server/api_token_service"
	"clustta/internal/server/models"
	"clustta/internal/server/oidc_service"
	"clustta/internal/server/user_service"
	"clustta/internal/studio_users_service"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

func setupOnboardingTestEnv(t *testing.T) (string, string) {
	t.Helper()

	prevConfig := CONFIG
	prevUsers := Users
	Users = map[string]models.StudioUserInfo{}
	t.Cleanup(func() {
		CONFIG = prevConfig
		Users = prevUsers
		email_service.Configure(email_service.Config{})
	})

	key := make([]byte, cryptoutil.KeySize)
	_, err := rand.Read(key)
	require.NoError(t, err)

	dbPath := filepath.Join(t.TempDir(), "studio_users.db")
	require.NoError(t, studio_users_service.InitDB(dbPath))

	CONFIG.Private = true
	CONFIG.StudioUsersDB = dbPath
	CONFIG.ServerName = "Test Studio"
	CONFIG.ServerURL = "https://studio.example.com"
	CONFIG.AuthSecretKey = base64.StdEncoding.EncodeToString(key)
	CONFIG.SMTPHost = ""
	CONFIG.SMTPFrom = ""
	CONFIG.SMTPEnabled = false
	email_service.Configure(email_service.Config{})

	db, err := sqlx.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	tx := db.MustBegin()
	adminUser, err := user_service.CreateUser(tx, "", "Admin", "User", "admin", "admin@example.com", "Secret123!")
	require.NoError(t, err)
	require.NoError(t, user_service.ActivateUser(tx, adminUser.Id))
	adminRole, err := studio_users_service.GetRoleByName(tx, "admin")
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE user SET role_id = ? WHERE id = ?`, adminRole.Id, adminUser.Id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	return dbPath, adminUser.Id
}

func TestAddStudioUserReactivatesSoftDeletedAndCreatesInvite(t *testing.T) {
	prevUsers := Users
	t.Cleanup(func() { Users = prevUsers })

	dbPath, adminID := setupOnboardingTestEnv(t)

	db, err := sqlx.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	tx := db.MustBegin()
	removedUser, err := user_service.CreateUser(tx, "", "Removed", "Artist", "removed", "removed@example.com", "Secret123!")
	require.NoError(t, err)
	userRole, err := studio_users_service.GetRoleByName(tx, "user")
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE user SET active = 0, is_deleted = 1, role_id = ? WHERE id = ?`, userRole.Id, removedUser.Id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	// 1. Re-adding a soft-deleted user reactivates them with the new role.
	body, _ := json.Marshal(map[string]string{"email": "Removed@Example.com", "role_name": "admin"})
	req := httptest.NewRequest(http.MethodPost, "/studio/person", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), apiUserContextKey, UserInfo{Id: adminID, Email: "admin@example.com"}))
	rec := httptest.NewRecorder()
	AddStudioUserHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var reactivateResp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reactivateResp))
	require.Equal(t, "reactivated", reactivateResp["status"])

	var active, isDeleted bool
	var roleName string
	require.NoError(t, db.QueryRow(`SELECT u.active, u.is_deleted, r.name FROM user u JOIN role r ON r.id = u.role_id WHERE u.id = ?`, removedUser.Id).Scan(&active, &isDeleted, &roleName))
	require.True(t, active)
	require.False(t, isDeleted)
	require.Equal(t, "admin", roleName)

	// 2. Adding an already active user returns 409 Conflict.
	req2 := httptest.NewRequest(http.MethodPost, "/studio/person", bytes.NewReader(body))
	req2 = req2.WithContext(context.WithValue(req2.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	rec2 := httptest.NewRecorder()
	AddStudioUserHandler(rec2, req2)
	require.Equal(t, http.StatusConflict, rec2.Code)

	// 3. Adding a new email creates a pending invitation with a copyable invite_url.
	inviteBody, _ := json.Marshal(map[string]string{"email": "newartist@example.com", "role_name": "user"})
	req3 := httptest.NewRequest(http.MethodPost, "/studio/person", bytes.NewReader(inviteBody))
	req3 = req3.WithContext(context.WithValue(req3.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	rec3 := httptest.NewRecorder()
	AddStudioUserHandler(rec3, req3)
	require.Equal(t, http.StatusCreated, rec3.Code, rec3.Body.String())

	var inviteResp map[string]any
	require.NoError(t, json.Unmarshal(rec3.Body.Bytes(), &inviteResp))
	require.Equal(t, "invited", inviteResp["status"])
	require.Equal(t, false, inviteResp["email_sent"])
	token, _ := inviteResp["token"].(string)
	require.Regexp(t, `^[A-Z2-9]{4}-[A-Z2-9]{4}-[A-Z2-9]{4}$`, token)
	inviteURL, _ := inviteResp["invite_url"].(string)
	require.True(t, strings.HasPrefix(inviteURL, "clustta://invite?"))
	require.Contains(t, inviteURL, token)

	// 4. Accepting the invitation works with lowercase/unhyphenated token even when registration_enabled = false.
	require.NoError(t, oidc_service.SavePolicy(db, oidc_service.PolicyView{
		LocalLoginEnabled:   true,
		RegistrationEnabled: false,
	}))

	normalizedInput := strings.ToLower(strings.ReplaceAll(token, "-", ""))
	acceptBody, _ := json.Marshal(map[string]string{
		"token":            normalizedInput,
		"first_name":       "New",
		"last_name":        "Artist",
		"username":         "newartist",
		"password":         "Secret123!",
		"confirm_password": "Secret123!",
	})
	req4 := httptest.NewRequest(http.MethodPost, "/auth/invite/accept", bytes.NewReader(acceptBody))
	rec4 := httptest.NewRecorder()
	AcceptInviteHandler(rec4, req4)
	require.Equal(t, http.StatusCreated, rec4.Code, rec4.Body.String())

	var createdEmail string
	require.NoError(t, db.Get(&createdEmail, `SELECT email FROM user WHERE username = 'newartist' AND active = 1 AND is_deleted = 0`))
	require.Equal(t, "newartist@example.com", createdEmail)
}

func TestOIDCInvitationOnlyConsumesInviteAndBlocksDeletedUser(t *testing.T) {
	prevUsers := Users
	t.Cleanup(func() { Users = prevUsers })

	dbPath, adminID := setupOnboardingTestEnv(t)
	db, err := sqlx.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	// Create invitation for OIDC user.
	body, _ := json.Marshal(map[string]string{"email": "sso-invitee@example.com", "role_name": "admin"})
	req := httptest.NewRequest(http.MethodPost, "/studio/person", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	rec := httptest.NewRecorder()
	AddStudioUserHandler(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code)

	provider := oidc_service.Provider{
		ID:               "prov-1",
		Slug:             "authentik",
		DisplayName:      "Authentik",
		IssuerURL:        "https://id.example.com",
		ClientID:         "cid",
		ProvisioningMode: oidc_service.ProvisioningInvitationOnly,
	}
	_, err = db.Exec(`INSERT INTO auth_provider (id, slug, display_name, issuer_url, client_id, encrypted_client_secret, enabled, provisioning_mode, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'enc', 1, ?, 1, 1)`,
		provider.ID, provider.Slug, provider.DisplayName, provider.IssuerURL, provider.ClientID, provider.ProvisioningMode)
	require.NoError(t, err)

	// Uninvited email fails.
	_, err = resolveOIDCUser(db, provider, oidc_service.Claims{
		Issuer:        provider.IssuerURL,
		Subject:       "sub-uninvited",
		Email:         "stranger@example.com",
		EmailVerified: true,
	})
	require.Error(t, err)

	// Invited email succeeds and receives invited role with has_local_password = 0.
	user, err := resolveOIDCUser(db, provider, oidc_service.Claims{
		Issuer:        provider.IssuerURL,
		Subject:       "sub-invited",
		Email:         "sso-invitee@example.com",
		EmailVerified: true,
		GivenName:     "SSO",
		FamilyName:    "Invitee",
	})
	require.NoError(t, err)
	require.Equal(t, "sso-invitee@example.com", user.Email)

	var hasLocal bool
	var roleName string
	require.NoError(t, db.QueryRow(`SELECT u.has_local_password, r.name FROM user u JOIN role r ON r.id = u.role_id WHERE u.id = ?`, user.Id).Scan(&hasLocal, &roleName))
	require.False(t, hasLocal)
	require.Equal(t, "admin", roleName)

	// Soft-deleted user cannot sign back in via OIDC until reactivated.
	_, err = db.Exec(`UPDATE user SET is_deleted = 1, active = 0 WHERE id = ?`, user.Id)
	require.NoError(t, err)
	_, err = resolveOIDCUser(db, provider, oidc_service.Claims{
		Issuer:        provider.IssuerURL,
		Subject:       "sub-invited",
		Email:         "sso-invitee@example.com",
		EmailVerified: true,
	})
	require.Error(t, err)
}

func TestStudioMailConfigEncryptionAndEnvPrecedence(t *testing.T) {
	prevUsers := Users
	t.Cleanup(func() { Users = prevUsers })

	dbPath, adminID := setupOnboardingTestEnv(t)

	saveBody, _ := json.Marshal(map[string]any{
		"enabled":    true,
		"host":       "smtp.example.com",
		"port":       587,
		"tls_mode":   "starttls",
		"username":   "mailer",
		"password":   "super-secret-pass",
		"from_email": "noreply@example.com",
		"from_name":  "Clustta Studio",
	})
	req := httptest.NewRequest(http.MethodPut, "/studio/mail", bytes.NewReader(saveBody))
	req = req.WithContext(context.WithValue(req.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	rec := httptest.NewRecorder()
	SaveStudioMailHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var mailResp studioMailView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mailResp))
	require.True(t, mailResp.Enabled)
	require.True(t, mailResp.HasPassword)
	require.True(t, mailResp.Configured)
	require.False(t, mailResp.ManagedByEnv)
	require.True(t, email_service.IsConfigured())

	// Verify DB stored encrypted password, not plaintext.
	db, err := sqlx.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	var encrypted string
	require.NoError(t, db.Get(&encrypted, `SELECT encrypted_password FROM studio_mail_config WHERE id = 1`))
	require.NotEmpty(t, encrypted)
	require.NotEqual(t, "super-secret-pass", encrypted)

	// When SMTP_HOST is set via env, SaveStudioMailHandler returns 409 Conflict.
	CONFIG.SMTPHost = "env-smtp.example.com"
	req2 := httptest.NewRequest(http.MethodPut, "/studio/mail", bytes.NewReader(saveBody))
	req2 = req2.WithContext(context.WithValue(req2.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	rec2 := httptest.NewRecorder()
	SaveStudioMailHandler(rec2, req2)
	require.Equal(t, http.StatusConflict, rec2.Code)
}

func TestAdminPasswordResetAndTokenRevocation(t *testing.T) {
	prevUsers := Users
	t.Cleanup(func() { Users = prevUsers })

	dbPath, adminID := setupOnboardingTestEnv(t)
	db, err := sqlx.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	tx := db.MustBegin()
	localUser, err := user_service.CreateUser(tx, "", "Local", "Artist", "localartist", "local@example.com", "Secret123!")
	require.NoError(t, err)
	require.NoError(t, user_service.ActivateUser(tx, localUser.Id))
	ssoUser, err := user_service.CreateUser(tx, "", "SSO", "Artist", "ssoartist", "sso@example.com", "Random123!")
	require.NoError(t, err)
	require.NoError(t, user_service.ActivateUser(tx, ssoUser.Id))
	_, err = tx.Exec(`UPDATE user SET has_local_password = 0 WHERE id = ?`, ssoUser.Id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	// Issue an active API token for localUser.
	rawAPIToken, err := api_token_service.CreateToken(db, localUser.Id)
	require.NoError(t, err)
	_, err = api_token_service.ValidateToken(db, rawAPIToken)
	require.NoError(t, err)

	// OIDC-only user reset is rejected.
	reqSSO := httptest.NewRequest(http.MethodPost, "/studio/person/"+ssoUser.Id+"/password-reset", nil)
	reqSSO.SetPathValue("user_id", ssoUser.Id)
	reqSSO = reqSSO.WithContext(context.WithValue(reqSSO.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	recSSO := httptest.NewRecorder()
	AdminPasswordResetHandler(recSSO, reqSSO)
	require.Equal(t, http.StatusBadRequest, recSSO.Code)

	// Local user reset generates token + reset_url.
	reqLocal := httptest.NewRequest(http.MethodPost, "/studio/person/"+localUser.Id+"/password-reset", nil)
	reqLocal.SetPathValue("user_id", localUser.Id)
	reqLocal = reqLocal.WithContext(context.WithValue(reqLocal.Context(), apiUserContextKey, UserInfo{Id: adminID}))
	recLocal := httptest.NewRecorder()
	AdminPasswordResetHandler(recLocal, reqLocal)
	require.Equal(t, http.StatusOK, recLocal.Code, recLocal.Body.String())

	var resetResp map[string]any
	require.NoError(t, json.Unmarshal(recLocal.Body.Bytes(), &resetResp))
	resetToken, _ := resetResp["token"].(string)
	require.Regexp(t, `^[A-Z2-9]{4}-[A-Z2-9]{4}-[A-Z2-9]{4}$`, resetToken)
	resetURL, _ := resetResp["reset_url"].(string)
	require.True(t, strings.HasPrefix(resetURL, "clustta://reset-password?"))
	require.Contains(t, resetURL, resetToken)

	// Complete password reset.
	completeBody, _ := json.Marshal(map[string]string{
		"token":            resetToken,
		"new_password":     "NewSecret123!",
		"confirm_password": "NewSecret123!",
	})
	reqComplete := httptest.NewRequest(http.MethodPost, "/auth/reset-password", bytes.NewReader(completeBody))
	recComplete := httptest.NewRecorder()
	ResetPasswordHandler(recComplete, reqComplete)
	require.Equal(t, http.StatusOK, recComplete.Code, recComplete.Body.String())

	// Prior API token is revoked, and new password authenticates.
	_, err = api_token_service.ValidateToken(db, rawAPIToken)
	require.Error(t, err)

	txCheck := db.MustBegin()
	defer txCheck.Rollback()
	_, ok, err := user_service.AuthenticateUser(txCheck, "local@example.com", "NewSecret123!")
	require.NoError(t, err)
	require.True(t, ok)

	// Reusing the same reset token fails.
	reqReuse := httptest.NewRequest(http.MethodPost, "/auth/reset-password", bytes.NewReader(completeBody))
	recReuse := httptest.NewRecorder()
	ResetPasswordHandler(recReuse, reqReuse)
	require.Equal(t, http.StatusNotFound, recReuse.Code)

	_ = time.Now()
}

func TestInviteAndResetBouncePages(t *testing.T) {
	setupOnboardingTestEnv(t)

	reqInvite := httptest.NewRequest(http.MethodGet, "/invite?token=ABCD-EFGH-2345", nil)
	recInvite := httptest.NewRecorder()
	InviteBounceHandler(recInvite, reqInvite)
	require.Equal(t, http.StatusOK, recInvite.Code)
	require.Contains(t, recInvite.Header().Get("Content-Type"), "text/html")
	require.Contains(t, recInvite.Body.String(), "clustta://invite?")
	require.Contains(t, recInvite.Body.String(), "ABCD-EFGH-2345")

	reqReset := httptest.NewRequest(http.MethodGet, "/reset-password?token=ZXCV-BNML-9876", nil)
	recReset := httptest.NewRecorder()
	ResetPasswordBounceHandler(recReset, reqReset)
	require.Equal(t, http.StatusOK, recReset.Code)
	require.Contains(t, recReset.Header().Get("Content-Type"), "text/html")
	require.Contains(t, recReset.Body.String(), "clustta://reset-password?")
	require.Contains(t, recReset.Body.String(), "ZXCV-BNML-9876")
}
