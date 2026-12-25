package main

import (
	"clustta/internal/cryptoutil"
	"clustta/internal/email_service"
	"clustta/internal/server/models"
	"clustta/internal/server/user_service"
	"clustta/internal/utils"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const (
	invitationTTL    = 7 * 24 * time.Hour
	passwordResetTTL = 30 * time.Minute
	tokenAlphabet    = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	tokenLength      = 12
)

type studioInvitationView struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	RoleName  string `json:"role_name"`
	InvitedBy string `json:"invited_by"`
	ExpiresAt int64  `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
	Expired   bool   `json:"expired"`
}

type studioMailView struct {
	Enabled      bool   `json:"enabled"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	TLSMode      string `json:"tls_mode"`
	Username     string `json:"username"`
	FromEmail    string `json:"from_email"`
	FromName     string `json:"from_name"`
	HasPassword  bool   `json:"has_password"`
	Configured   bool   `json:"configured"`
	ManagedByEnv bool   `json:"managed_by_env"`
}

func generateOpaqueToken() (string, string, error) {
	raw := make([]byte, tokenLength)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	chars := make([]byte, tokenLength)
	for i, b := range raw {
		chars[i] = tokenAlphabet[int(b)%len(tokenAlphabet)]
	}
	code := string(chars[0:4]) + "-" + string(chars[4:8]) + "-" + string(chars[8:12])
	return code, hashToken(code), nil
}

func normalizeOpaqueToken(token string) string {
	upper := strings.ToUpper(strings.TrimSpace(token))
	upper = strings.ReplaceAll(upper, "-", "")
	upper = strings.ReplaceAll(upper, " ", "")
	return upper
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(normalizeOpaqueToken(token)))
	return hex.EncodeToString(sum[:])
}

func buildClientDeepLink(action, serverURL, token string) string {
	query := url.Values{
		"server": []string{serverURL},
		"token":  []string{token},
		"studio": []string{studioDisplayName()},
	}
	return fmt.Sprintf("clustta://%s?%s", action, query.Encode())
}

func buildWebBounceLink(action, serverURL, token string) string {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	return fmt.Sprintf("%s/%s?token=%s", base, action, url.QueryEscape(token))
}

func studioBaseURL(r *http.Request) string {
	if base := strings.TrimRight(strings.TrimSpace(CONFIG.ServerURL), "/"); base != "" {
		return base
	}
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + r.Host
}

func isMailManagedByEnv() bool {
	return strings.TrimSpace(CONFIG.SMTPHost) != ""
}

func envMailConfig() email_service.Config {
	enabled := strings.TrimSpace(CONFIG.SMTPHost) != "" && strings.TrimSpace(CONFIG.SMTPFrom) != ""
	if raw, ok := os.LookupEnv("SMTP_ENABLED"); ok {
		enabled = strings.EqualFold(strings.TrimSpace(raw), "true") || strings.TrimSpace(raw) == "1"
	} else if CONFIG.SMTPEnabled {
		enabled = true
	}
	fromName := strings.TrimSpace(CONFIG.SMTPFromName)
	if fromName == "" {
		fromName = CONFIG.ServerName
	}
	if fromName == "" {
		fromName = "Clustta Studio"
	}
	return email_service.Config{
		Enabled:  enabled,
		Host:     CONFIG.SMTPHost,
		Port:     CONFIG.SMTPPort,
		TLSMode:  email_service.NormalizeTLSMode(CONFIG.SMTPTLSMode),
		Username: CONFIG.SMTPUser,
		Password: CONFIG.SMTPPassword,
		From:     CONFIG.SMTPFrom,
		FromName: fromName,
	}
}

func loadDBMailConfig(db *sqlx.DB) (email_service.Config, bool, error) {
	var row struct {
		Enabled           bool   `db:"enabled"`
		Host              string `db:"host"`
		Port              int    `db:"port"`
		TLSMode           string `db:"tls_mode"`
		Username          string `db:"username"`
		EncryptedPassword string `db:"encrypted_password"`
		FromEmail         string `db:"from_email"`
		FromName          string `db:"from_name"`
	}
	err := db.Get(&row, `SELECT enabled, host, port, tls_mode, username, encrypted_password, from_email, from_name FROM studio_mail_config WHERE id = 1`)
	if err != nil {
		if err == sql.ErrNoRows {
			return email_service.Config{Port: 587, TLSMode: email_service.TLSModeStartTLS}, false, nil
		}
		return email_service.Config{}, false, err
	}
	password := ""
	hasPassword := row.EncryptedPassword != ""
	if hasPassword && CONFIG.AuthSecretKey != "" {
		key, keyErr := cryptoutil.DecodeKey(CONFIG.AuthSecretKey)
		if keyErr != nil {
			return email_service.Config{}, hasPassword, keyErr
		}
		plain, decErr := cryptoutil.Decrypt(key, row.EncryptedPassword)
		if decErr != nil {
			return email_service.Config{}, hasPassword, decErr
		}
		password = string(plain)
	}
	return email_service.Config{
		Enabled:  row.Enabled,
		Host:     row.Host,
		Port:     row.Port,
		TLSMode:  email_service.NormalizeTLSMode(row.TLSMode),
		Username: row.Username,
		Password: password,
		From:     row.FromEmail,
		FromName: row.FromName,
	}, hasPassword, nil
}

func initMailService() error {
	if isMailManagedByEnv() {
		email_service.Configure(envMailConfig())
		return nil
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		return err
	}
	defer db.Close()
	cfg, _, err := loadDBMailConfig(db)
	if err != nil {
		return err
	}
	email_service.Configure(cfg)
	return nil
}

func studioDisplayName() string {
	if strings.TrimSpace(CONFIG.ServerName) != "" {
		return CONFIG.ServerName
	}
	return "Clustta Studio"
}

func sendInvitationEmail(recipient, roleName, serverURL, webLink, code string) (bool, string) {
	if !email_service.IsConfigured() {
		return false, ""
	}
	studioName := studioDisplayName()
	subject := fmt.Sprintf("You are invited to join %s", studioName)
	body, htmlBody := email_service.RenderInvitationEmail(studioName, roleName, serverURL, webLink, code)
	if err := email_service.SendEmail(subject, body, htmlBody, recipient); err != nil {
		log.Printf("[Mail] Failed to send invitation to %s: %v", recipient, err)
		return false, err.Error()
	}
	return true, ""
}

func sendPasswordResetEmail(recipient, serverURL, webLink, code string) (bool, string) {
	if !email_service.IsConfigured() {
		return false, ""
	}
	studioName := studioDisplayName()
	subject := fmt.Sprintf("Reset your %s password", studioName)
	body, htmlBody := email_service.RenderPasswordResetEmail(studioName, serverURL, webLink, code)
	if err := email_service.SendEmail(subject, body, htmlBody, recipient); err != nil {
		log.Printf("[Mail] Failed to send password reset to %s: %v", recipient, err)
		return false, err.Error()
	}
	return true, ""
}

// AddStudioUserHandler adds a user to the studio by reactivating a removed account or creating an invitation.
func AddStudioUserHandler(w http.ResponseWriter, r *http.Request) {
	requestingUser, ok := requireAdminUser(w, r, "Only admins can add users")
	if !ok {
		return
	}

	var payload struct {
		Email    string `json:"email"`
		RoleName string `json:"role_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	email := strings.ToLower(strings.TrimSpace(payload.Email))
	if email == "" || !utils.ValidateEmail(email) {
		SendErrorResponse(w, "A valid email address is required", http.StatusBadRequest)
		return
	}

	roleName := strings.ToLower(strings.TrimSpace(payload.RoleName))
	if roleName == "" {
		roleName = "user"
	}
	if roleName != "admin" && roleName != "user" && roleName != "guest" {
		SendErrorResponse(w, "Invalid role name: "+roleName, http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		SendErrorResponse(w, "Error starting transaction", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var roleID string
	if err := tx.Get(&roleID, `SELECT id FROM role WHERE LOWER(name) = ?`, roleName); err != nil {
		SendErrorResponse(w, "Invalid role name: "+roleName, http.StatusBadRequest)
		return
	}

	var existing struct {
		ID        string `db:"id"`
		FirstName string `db:"first_name"`
		LastName  string `db:"last_name"`
		Username  string `db:"username"`
		Email     string `db:"email"`
		Active    bool   `db:"active"`
		IsDeleted bool   `db:"is_deleted"`
	}
	err = tx.Get(&existing, `SELECT id, first_name, last_name, username, email, active, is_deleted FROM user WHERE LOWER(email) = ? LIMIT 1`, email)
	if err != nil && err != sql.ErrNoRows {
		SendErrorResponse(w, "Error looking up user", http.StatusInternalServerError)
		return
	}

	now := time.Now().Unix()
	if err == nil {
		if existing.Active && !existing.IsDeleted {
			SendErrorResponse(w, "User is already a member of this studio", http.StatusConflict)
			return
		}
		if _, err := tx.Exec(`UPDATE user SET is_deleted = 0, active = 1, role_id = ? WHERE id = ?`, roleID, existing.ID); err != nil {
			SendErrorResponse(w, "Error reactivating user", http.StatusInternalServerError)
			return
		}
		_, _ = tx.Exec(`UPDATE studio_invitation SET accepted_at = COALESCE(accepted_at, ?) WHERE LOWER(email) = ? AND accepted_at IS NULL AND revoked_at IS NULL`, now, email)
		if err := tx.Commit(); err != nil {
			SendErrorResponse(w, "Error reactivating user", http.StatusInternalServerError)
			return
		}
		_ = GetUsers()
		actorName := formatStudioActorName(requestingUser.FirstName, requestingUser.LastName, requestingUser.Username)
		_ = recordStudioDashboardActivity(db, studioActivityItem{
			Type:       "member.added",
			StudioID:   CONFIG.InstallationID,
			StudioName: studioDisplayLabel(),
			ActorID:    requestingUser.Id,
			ActorName:  actorName,
			Summary:    fmt.Sprintf("re-added %s to %s", formatStudioActorName(existing.FirstName, existing.LastName, existing.Username), studioDisplayLabel()),
		})
		_ = createStudioDashboardNotification(db, existing.ID, studioNotificationItem{
			Kind:  "studio_invite",
			Title: fmt.Sprintf("Welcome back to %s", studioDisplayLabel()),
			Body:  fmt.Sprintf("%s restored your access as %s.", actorName, roleName),
		})
		reactivated := models.StudioUserInfo{
			Id:         existing.ID,
			FirstName:  existing.FirstName,
			LastName:   existing.LastName,
			UserName:   existing.Username,
			Email:      existing.Email,
			Active:     true,
			RoleName:   roleName,
			StudioName: CONFIG.ServerName,
			RoleId:     roleID,
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "reactivated",
			"user":   reactivated,
		})
		return
	}

	if _, err := tx.Exec(`UPDATE studio_invitation SET revoked_at = ? WHERE LOWER(email) = ? AND accepted_at IS NULL AND revoked_at IS NULL`, now, email); err != nil {
		SendErrorResponse(w, "Error preparing invitation", http.StatusInternalServerError)
		return
	}

	rawToken, tokenHash, err := generateOpaqueToken()
	if err != nil {
		SendErrorResponse(w, "Error generating invitation token", http.StatusInternalServerError)
		return
	}

	inviteID := uuid.NewString()
	expiresAt := time.Now().Add(invitationTTL).Unix()
	_, err = tx.Exec(
		`INSERT INTO studio_invitation (id, email, role_id, token_hash, invited_by, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		inviteID, email, roleID, tokenHash, requestingUser.Id, expiresAt, now,
	)
	if err != nil {
		SendErrorResponse(w, "Error creating invitation", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		SendErrorResponse(w, "Error saving invitation", http.StatusInternalServerError)
		return
	}

	serverURL := studioBaseURL(r)
	inviteURL := buildClientDeepLink("invite", serverURL, rawToken)
	webInviteURL := buildWebBounceLink("invite", serverURL, rawToken)
	emailSent, emailErr := sendInvitationEmail(email, roleName, serverURL, webInviteURL, rawToken)

	writeJSON(w, http.StatusCreated, map[string]any{
		"status": "invited",
		"invitation": studioInvitationView{
			ID:        inviteID,
			Email:     email,
			RoleName:  roleName,
			InvitedBy: requestingUser.Id,
			ExpiresAt: expiresAt,
			CreatedAt: now,
			Expired:   false,
		},
		"invite_url":  inviteURL,
		"token":       rawToken,
		"email_sent":  emailSent,
		"email_error": emailErr,
	})
}

// ListStudioInvitationsHandler returns active/expired pending invitations.
func ListStudioInvitationsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can view invitations"); !ok {
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var rows []struct {
		ID        string `db:"id"`
		Email     string `db:"email"`
		RoleName  string `db:"role_name"`
		InvitedBy string `db:"invited_by"`
		ExpiresAt int64  `db:"expires_at"`
		CreatedAt int64  `db:"created_at"`
	}
	err = db.Select(&rows, `
		SELECT i.id, i.email, r.name AS role_name, i.invited_by, i.expires_at, i.created_at
		FROM studio_invitation i
		JOIN role r ON r.id = i.role_id
		WHERE i.accepted_at IS NULL AND i.revoked_at IS NULL
		ORDER BY i.created_at DESC
	`)
	if err != nil {
		SendErrorResponse(w, "Error fetching invitations", http.StatusInternalServerError)
		return
	}

	now := time.Now().Unix()
	views := make([]studioInvitationView, 0, len(rows))
	for _, row := range rows {
		views = append(views, studioInvitationView{
			ID:        row.ID,
			Email:     row.Email,
			RoleName:  row.RoleName,
			InvitedBy: row.InvitedBy,
			ExpiresAt: row.ExpiresAt,
			CreatedAt: row.CreatedAt,
			Expired:   now > row.ExpiresAt,
		})
	}
	writeJSON(w, http.StatusOK, views)
}

// ResendStudioInvitationHandler rotates an invitation token and resends email if SMTP is configured.
func ResendStudioInvitationHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can manage invitations"); !ok {
		return
	}
	inviteID := r.PathValue("id")
	if inviteID == "" {
		SendErrorResponse(w, "invitation id is required", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var row struct {
		ID        string `db:"id"`
		Email     string `db:"email"`
		RoleName  string `db:"role_name"`
		InvitedBy string `db:"invited_by"`
		CreatedAt int64  `db:"created_at"`
	}
	err = db.Get(&row, `
		SELECT i.id, i.email, r.name AS role_name, i.invited_by, i.created_at
		FROM studio_invitation i
		JOIN role r ON r.id = i.role_id
		WHERE i.id = ? AND i.accepted_at IS NULL AND i.revoked_at IS NULL
	`, inviteID)
	if err != nil {
		if err == sql.ErrNoRows {
			SendErrorResponse(w, "Invitation not found", http.StatusNotFound)
			return
		}
		SendErrorResponse(w, "Error loading invitation", http.StatusInternalServerError)
		return
	}

	rawToken, tokenHash, err := generateOpaqueToken()
	if err != nil {
		SendErrorResponse(w, "Error generating invitation token", http.StatusInternalServerError)
		return
	}
	expiresAt := time.Now().Add(invitationTTL).Unix()
	if _, err := db.Exec(`UPDATE studio_invitation SET token_hash = ?, expires_at = ? WHERE id = ?`, tokenHash, expiresAt, inviteID); err != nil {
		SendErrorResponse(w, "Error updating invitation", http.StatusInternalServerError)
		return
	}

	serverURL := studioBaseURL(r)
	inviteURL := buildClientDeepLink("invite", serverURL, rawToken)
	webInviteURL := buildWebBounceLink("invite", serverURL, rawToken)
	emailSent, emailErr := sendInvitationEmail(row.Email, row.RoleName, serverURL, webInviteURL, rawToken)

	writeJSON(w, http.StatusOK, map[string]any{
		"invitation": studioInvitationView{
			ID:        row.ID,
			Email:     row.Email,
			RoleName:  row.RoleName,
			InvitedBy: row.InvitedBy,
			ExpiresAt: expiresAt,
			CreatedAt: row.CreatedAt,
			Expired:   false,
		},
		"invite_url":  inviteURL,
		"token":       rawToken,
		"email_sent":  emailSent,
		"email_error": emailErr,
	})
}

// RevokeStudioInvitationHandler revokes a pending studio invitation.
func RevokeStudioInvitationHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can revoke invitations"); !ok {
		return
	}
	inviteID := r.PathValue("id")
	if inviteID == "" {
		SendErrorResponse(w, "invitation id is required", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	res, err := db.Exec(`UPDATE studio_invitation SET revoked_at = ? WHERE id = ? AND accepted_at IS NULL AND revoked_at IS NULL`, time.Now().Unix(), inviteID)
	if err != nil {
		SendErrorResponse(w, "Error revoking invitation", http.StatusInternalServerError)
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		SendErrorResponse(w, "Invitation not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "Invitation revoked"})
}

// GetInviteHandler validates a pending invitation token for onboarding UI.
func GetInviteHandler(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		SendErrorResponse(w, "token is required", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var inv struct {
		ID        string `db:"id"`
		Email     string `db:"email"`
		RoleName  string `db:"role_name"`
		ExpiresAt int64  `db:"expires_at"`
	}
	err = db.Get(&inv, `
		SELECT i.id, i.email, r.name AS role_name, i.expires_at
		FROM studio_invitation i
		JOIN role r ON r.id = i.role_id
		WHERE i.token_hash = ? AND i.accepted_at IS NULL AND i.revoked_at IS NULL
	`, hashToken(token))
	if err != nil {
		if err == sql.ErrNoRows {
			SendErrorResponse(w, "Invitation not found", http.StatusNotFound)
			return
		}
		SendErrorResponse(w, "Error checking invitation", http.StatusInternalServerError)
		return
	}

	if time.Now().Unix() > inv.ExpiresAt {
		SendErrorResponse(w, "Invitation has expired", http.StatusGone)
		return
	}

	authCaps := studioAuthenticationCapabilities()
	writeJSON(w, http.StatusOK, map[string]any{
		"id":                  inv.ID,
		"email":               inv.Email,
		"role_name":           inv.RoleName,
		"studio_name":         studioDisplayName(),
		"expires_at":          inv.ExpiresAt,
		"local_login_enabled": authCaps.LocalLoginEnabled,
		"providers":           authCaps.Providers,
	})
}

// AcceptInviteHandler creates a local account from a valid studio invitation.
func AcceptInviteHandler(w http.ResponseWriter, r *http.Request) {
	if !authenticationPolicyAllows(false) {
		SendErrorResponse(w, "Local password login is disabled", http.StatusForbidden)
		return
	}

	var payload struct {
		Token           string `json:"token"`
		FirstName       string `json:"first_name"`
		LastName        string `json:"last_name"`
		Username        string `json:"username"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	payload.Token = strings.TrimSpace(payload.Token)
	payload.FirstName = strings.TrimSpace(payload.FirstName)
	payload.LastName = strings.TrimSpace(payload.LastName)
	payload.Username = strings.TrimSpace(payload.Username)
	if payload.Token == "" || payload.FirstName == "" || payload.LastName == "" || payload.Username == "" || payload.Password == "" || payload.ConfirmPassword == "" {
		SendErrorResponse(w, "All fields are required", http.StatusBadRequest)
		return
	}
	if payload.Password != payload.ConfirmPassword {
		SendErrorResponse(w, "password and confirm_password must match", http.StatusBadRequest)
		return
	}
	if valid, errMsg := user_service.ValidatePassword(payload.Password); !valid {
		SendErrorResponse(w, errMsg, http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		SendErrorResponse(w, "Error starting transaction", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var inv struct {
		ID        string `db:"id"`
		Email     string `db:"email"`
		RoleID    string `db:"role_id"`
		ExpiresAt int64  `db:"expires_at"`
	}
	err = tx.Get(&inv, `
		SELECT id, email, role_id, expires_at
		FROM studio_invitation
		WHERE token_hash = ? AND accepted_at IS NULL AND revoked_at IS NULL
	`, hashToken(payload.Token))
	if err != nil {
		if err == sql.ErrNoRows {
			SendErrorResponse(w, "Invitation is invalid or already used", http.StatusNotFound)
			return
		}
		SendErrorResponse(w, "Error loading invitation", http.StatusInternalServerError)
		return
	}
	if time.Now().Unix() > inv.ExpiresAt {
		SendErrorResponse(w, "Invitation has expired", http.StatusGone)
		return
	}

	var existingCount int
	if err := tx.Get(&existingCount, `SELECT COUNT(*) FROM user WHERE LOWER(email) = ?`, strings.ToLower(inv.Email)); err != nil {
		SendErrorResponse(w, "Error checking email", http.StatusInternalServerError)
		return
	}
	if existingCount > 0 {
		SendErrorResponse(w, "An account for this email already exists; ask an administrator to reactivate it", http.StatusConflict)
		return
	}

	usernameTaken, err := user_service.UsernameExists(tx, payload.Username)
	if err != nil {
		SendErrorResponse(w, "Error checking username", http.StatusInternalServerError)
		return
	}
	if usernameTaken {
		SendErrorResponse(w, "Username already taken", http.StatusConflict)
		return
	}

	createdUser, err := user_service.CreateUser(tx, "", payload.FirstName, payload.LastName, payload.Username, strings.ToLower(inv.Email), payload.Password)
	if err != nil {
		SendErrorResponse(w, "Error creating user", http.StatusInternalServerError)
		return
	}
	if err := user_service.ActivateUser(tx, createdUser.Id); err != nil {
		SendErrorResponse(w, "Error activating user", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`UPDATE user SET role_id = ?, has_local_password = 1 WHERE id = ?`, inv.RoleID, createdUser.Id); err != nil {
		SendErrorResponse(w, "Error assigning role", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`UPDATE studio_invitation SET accepted_at = ? WHERE id = ?`, time.Now().Unix(), inv.ID); err != nil {
		SendErrorResponse(w, "Error accepting invitation", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		SendErrorResponse(w, "Error completing registration", http.StatusInternalServerError)
		return
	}

	_ = GetUsers()
	writeJSON(w, http.StatusCreated, UserInfo{
		Id:        createdUser.Id,
		FirstName: createdUser.FirstName,
		LastName:  createdUser.LastName,
		Username:  createdUser.UserName,
		Email:     createdUser.Email,
	})
}

// GetStudioMailHandler returns current SMTP configuration metadata without exposing secrets.
func GetStudioMailHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can view mail settings"); !ok {
		return
	}

	if isMailManagedByEnv() {
		cfg := envMailConfig()
		writeJSON(w, http.StatusOK, studioMailView{
			Enabled:      cfg.Enabled,
			Host:         cfg.Host,
			Port:         cfg.Port,
			TLSMode:      cfg.TLSMode,
			Username:     cfg.Username,
			FromEmail:    cfg.From,
			FromName:     cfg.FromName,
			HasPassword:  cfg.Password != "",
			Configured:   cfg.IsReady(),
			ManagedByEnv: true,
		})
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	cfg, hasPassword, err := loadDBMailConfig(db)
	if err != nil {
		SendErrorResponse(w, "Error loading mail configuration", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, studioMailView{
		Enabled:      cfg.Enabled,
		Host:         cfg.Host,
		Port:         cfg.Port,
		TLSMode:      cfg.TLSMode,
		Username:     cfg.Username,
		FromEmail:    cfg.From,
		FromName:     cfg.FromName,
		HasPassword:  hasPassword,
		Configured:   cfg.IsReady(),
		ManagedByEnv: false,
	})
}

// SaveStudioMailHandler validates and persists SMTP settings in studio_mail_config.
func SaveStudioMailHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can update mail settings"); !ok {
		return
	}
	if isMailManagedByEnv() {
		SendErrorResponse(w, "Mail settings are managed by environment variables", http.StatusConflict)
		return
	}

	var payload struct {
		Enabled       bool   `json:"enabled"`
		Host          string `json:"host"`
		Port          int    `json:"port"`
		TLSMode       string `json:"tls_mode"`
		Username      string `json:"username"`
		Password      string `json:"password"`
		ClearPassword bool   `json:"clear_password"`
		FromEmail     string `json:"from_email"`
		FromName      string `json:"from_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	payload.Host = strings.TrimSpace(payload.Host)
	payload.Username = strings.TrimSpace(payload.Username)
	payload.FromEmail = strings.TrimSpace(payload.FromEmail)
	payload.FromName = strings.TrimSpace(payload.FromName)
	tlsMode := email_service.NormalizeTLSMode(payload.TLSMode)
	if payload.Port <= 0 {
		if tlsMode == email_service.TLSModeTLS {
			payload.Port = 465
		} else {
			payload.Port = 587
		}
	}
	if payload.Port > 65535 {
		SendErrorResponse(w, "port must be between 1 and 65535", http.StatusBadRequest)
		return
	}
	if payload.Enabled {
		if payload.Host == "" {
			SendErrorResponse(w, "host is required when mail is enabled", http.StatusBadRequest)
			return
		}
		if payload.FromEmail == "" || !utils.ValidateEmail(payload.FromEmail) {
			SendErrorResponse(w, "A valid from_email is required when mail is enabled", http.StatusBadRequest)
			return
		}
	} else if payload.FromEmail != "" && !utils.ValidateEmail(payload.FromEmail) {
		SendErrorResponse(w, "Invalid from_email format", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var existingEncrypted string
	_ = db.Get(&existingEncrypted, `SELECT encrypted_password FROM studio_mail_config WHERE id = 1`)

	encryptedPassword := existingEncrypted
	if payload.ClearPassword {
		encryptedPassword = ""
	} else if payload.Password != "" {
		if CONFIG.AuthSecretKey == "" {
			SendErrorResponse(w, "Authentication secret key is not configured", http.StatusInternalServerError)
			return
		}
		key, keyErr := cryptoutil.DecodeKey(CONFIG.AuthSecretKey)
		if keyErr != nil {
			SendErrorResponse(w, "Authentication secret key is invalid", http.StatusInternalServerError)
			return
		}
		encryptedPassword, err = cryptoutil.Encrypt(key, []byte(payload.Password))
		if err != nil {
			SendErrorResponse(w, "Could not encrypt SMTP password", http.StatusInternalServerError)
			return
		}
	}

	_, err = db.Exec(`
		INSERT INTO studio_mail_config (id, enabled, host, port, tls_mode, username, encrypted_password, from_email, from_name, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			enabled = excluded.enabled,
			host = excluded.host,
			port = excluded.port,
			tls_mode = excluded.tls_mode,
			username = excluded.username,
			encrypted_password = excluded.encrypted_password,
			from_email = excluded.from_email,
			from_name = excluded.from_name,
			updated_at = excluded.updated_at
	`, payload.Enabled, payload.Host, payload.Port, tlsMode, payload.Username, encryptedPassword, payload.FromEmail, payload.FromName, time.Now().Unix())
	if err != nil {
		SendErrorResponse(w, "Could not save mail configuration", http.StatusInternalServerError)
		return
	}

	cfg, hasPassword, err := loadDBMailConfig(db)
	if err != nil {
		SendErrorResponse(w, "Mail configuration saved but could not reload", http.StatusInternalServerError)
		return
	}
	email_service.Configure(cfg)

	writeJSON(w, http.StatusOK, studioMailView{
		Enabled:      cfg.Enabled,
		Host:         cfg.Host,
		Port:         cfg.Port,
		TLSMode:      cfg.TLSMode,
		Username:     cfg.Username,
		FromEmail:    cfg.From,
		FromName:     cfg.FromName,
		HasPassword:  hasPassword,
		Configured:   cfg.IsReady(),
		ManagedByEnv: false,
	})
}

// TestStudioMailHandler sends a test email using the currently active SMTP configuration.
func TestStudioMailHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdminUser(w, r, "Only admins can test mail settings")
	if !ok {
		return
	}

	var payload struct {
		To string `json:"to"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}
	recipient := strings.TrimSpace(payload.To)
	if recipient == "" {
		recipient = adminUser.Email
	}
	if !utils.ValidateEmail(recipient) {
		SendErrorResponse(w, "A valid recipient email is required", http.StatusBadRequest)
		return
	}

	if !email_service.IsConfigured() {
		SendErrorResponse(w, "Mail server is not configured or enabled", http.StatusBadRequest)
		return
	}

	studioName := studioDisplayName()
	subject := fmt.Sprintf("%s test email", studioName)
	body, htmlBody := email_service.RenderTestEmail(studioName)
	if err := email_service.SendEmail(subject, body, htmlBody, recipient); err != nil {
		SendErrorResponse(w, err.Error(), http.StatusBadRequest)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "to": recipient})
}

// AdminPasswordResetHandler creates a single-use password reset link for a local studio user.
func AdminPasswordResetHandler(w http.ResponseWriter, r *http.Request) {
	adminUser, ok := requireAdminUser(w, r, "Only admins can reset user passwords")
	if !ok {
		return
	}

	userID := strings.TrimSpace(r.PathValue("user_id"))
	if userID == "" {
		SendErrorResponse(w, "user_id is required", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var target struct {
		ID               string `db:"id"`
		Email            string `db:"email"`
		Active           bool   `db:"active"`
		IsDeleted        bool   `db:"is_deleted"`
		HasLocalPassword bool   `db:"has_local_password"`
	}
	err = db.Get(&target, `SELECT id, email, active, is_deleted, has_local_password FROM user WHERE id = ?`, userID)
	if err != nil {
		if err == sql.ErrNoRows {
			SendErrorResponse(w, "User not found", http.StatusNotFound)
			return
		}
		SendErrorResponse(w, "Error looking up user", http.StatusInternalServerError)
		return
	}
	if !target.Active || target.IsDeleted {
		SendErrorResponse(w, "User is not active", http.StatusNotFound)
		return
	}
	if !target.HasLocalPassword {
		SendErrorResponse(w, "This user signs in with SSO and has no local password", http.StatusBadRequest)
		return
	}

	rawToken, tokenHash, err := generateOpaqueToken()
	if err != nil {
		SendErrorResponse(w, "Error generating reset token", http.StatusInternalServerError)
		return
	}
	now := time.Now().Unix()
	expiresAt := time.Now().Add(passwordResetTTL).Unix()
	if _, err := db.Exec(
		`INSERT INTO password_reset_token (id, user_id, token_hash, created_by, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), target.ID, tokenHash, adminUser.Id, expiresAt, now,
	); err != nil {
		SendErrorResponse(w, "Error creating password reset token", http.StatusInternalServerError)
		return
	}

	serverURL := studioBaseURL(r)
	resetURL := buildClientDeepLink("reset-password", serverURL, rawToken)
	webResetURL := buildWebBounceLink("reset-password", serverURL, rawToken)
	emailSent, emailErr := sendPasswordResetEmail(target.Email, serverURL, webResetURL, rawToken)

	writeJSON(w, http.StatusOK, map[string]any{
		"reset_url":   resetURL,
		"token":       rawToken,
		"expires_at":  expiresAt,
		"email_sent":  emailSent,
		"email_error": emailErr,
	})
}

// ForgotPasswordHandler initiates self-service password reset when SMTP and local login are enabled.
func ForgotPasswordHandler(w http.ResponseWriter, r *http.Request) {
	if !authenticationPolicyAllows(false) {
		SendErrorResponse(w, "Local password login is disabled", http.StatusForbidden)
		return
	}
	if !email_service.IsConfigured() {
		SendErrorResponse(w, "Mail server is not configured; ask a studio administrator for a reset link", http.StatusServiceUnavailable)
		return
	}

	var payload struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	email := strings.ToLower(strings.TrimSpace(payload.Email))
	if email == "" || !utils.ValidateEmail(email) {
		SendErrorResponse(w, "A valid email address is required", http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var target struct {
		ID    string `db:"id"`
		Email string `db:"email"`
	}
	err = db.Get(&target, `SELECT id, email FROM user WHERE LOWER(email) = ? AND active = 1 AND is_deleted = 0 AND has_local_password = 1 LIMIT 1`, email)
	if err == nil {
		rawToken, tokenHash, tokErr := generateOpaqueToken()
		if tokErr == nil {
			now := time.Now().Unix()
			expiresAt := time.Now().Add(passwordResetTTL).Unix()
			if _, insErr := db.Exec(
				`INSERT INTO password_reset_token (id, user_id, token_hash, created_by, expires_at, created_at) VALUES (?, ?, ?, '', ?, ?)`,
				uuid.NewString(), target.ID, tokenHash, expiresAt, now,
			); insErr == nil {
				serverURL := studioBaseURL(r)
				webResetURL := buildWebBounceLink("reset-password", serverURL, rawToken)
				sendPasswordResetEmail(target.Email, serverURL, webResetURL, rawToken)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"message": "If an eligible account exists, a password reset email has been sent",
	})
}

// ResetPasswordHandler completes a password reset using a single-use token and revokes active API tokens.
func ResetPasswordHandler(w http.ResponseWriter, r *http.Request) {
	if !authenticationPolicyAllows(false) {
		SendErrorResponse(w, "Local password login is disabled", http.StatusForbidden)
		return
	}

	var payload struct {
		Token           string `json:"token"`
		NewPassword     string `json:"new_password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	payload.Token = strings.TrimSpace(payload.Token)
	if payload.Token == "" || payload.NewPassword == "" || payload.ConfirmPassword == "" {
		SendErrorResponse(w, "token, new_password, and confirm_password are required", http.StatusBadRequest)
		return
	}
	if payload.NewPassword != payload.ConfirmPassword {
		SendErrorResponse(w, "new_password and confirm_password must match", http.StatusBadRequest)
		return
	}
	if valid, errMsg := user_service.ValidatePassword(payload.NewPassword); !valid {
		SendErrorResponse(w, errMsg, http.StatusBadRequest)
		return
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		SendErrorResponse(w, "Error connecting to database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		SendErrorResponse(w, "Error starting transaction", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var resetRow struct {
		ID               string `db:"id"`
		UserID           string `db:"user_id"`
		ExpiresAt        int64  `db:"expires_at"`
		Active           bool   `db:"active"`
		IsDeleted        bool   `db:"is_deleted"`
		HasLocalPassword bool   `db:"has_local_password"`
	}
	err = tx.Get(&resetRow, `
		SELECT p.id, p.user_id, p.expires_at, u.active, u.is_deleted, u.has_local_password
		FROM password_reset_token p
		JOIN user u ON u.id = p.user_id
		WHERE p.token_hash = ? AND p.used_at IS NULL
	`, hashToken(payload.Token))
	if err != nil {
		if err == sql.ErrNoRows {
			SendErrorResponse(w, "Reset token is invalid or already used", http.StatusNotFound)
			return
		}
		SendErrorResponse(w, "Error verifying reset token", http.StatusInternalServerError)
		return
	}
	if time.Now().Unix() > resetRow.ExpiresAt {
		SendErrorResponse(w, "Reset token has expired", http.StatusGone)
		return
	}
	if !resetRow.Active || resetRow.IsDeleted || !resetRow.HasLocalPassword {
		SendErrorResponse(w, "Account is not eligible for local password reset", http.StatusBadRequest)
		return
	}

	if err := user_service.UpdatePassword(tx, resetRow.UserID, payload.NewPassword); err != nil {
		SendErrorResponse(w, "Error updating password", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`UPDATE password_reset_token SET used_at = ? WHERE id = ?`, time.Now().Unix(), resetRow.ID); err != nil {
		SendErrorResponse(w, "Error updating reset token", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`DELETE FROM api_token WHERE user_id = ?`, resetRow.UserID); err != nil {
		SendErrorResponse(w, "Error revoking active tokens", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		SendErrorResponse(w, "Error completing password reset", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"message": "Password has been reset successfully"})
}

// InviteBounceHandler serves a browser page that forwards to clustta://invite and lets users copy the code.
func InviteBounceHandler(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		SendErrorResponse(w, "token is required", http.StatusBadRequest)
		return
	}
	serverURL := studioBaseURL(r)
	studioName := studioDisplayName()
	deepLink := buildClientDeepLink("invite", serverURL, token)
	page := email_service.RenderDeepLinkBouncePage(
		fmt.Sprintf("Join %s on Clustta", studioName),
		fmt.Sprintf("Open %s in Clustta", studioName),
		"Launching Clustta Desktop to accept your studio invitation. If it does not open automatically, click Open in Clustta or copy the code below.",
		deepLink,
		token,
		serverURL,
	)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
}

// ResetPasswordBounceHandler serves a browser page that forwards to clustta://reset-password and lets users copy the code.
func ResetPasswordBounceHandler(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		SendErrorResponse(w, "token is required", http.StatusBadRequest)
		return
	}
	serverURL := studioBaseURL(r)
	studioName := studioDisplayName()
	deepLink := buildClientDeepLink("reset-password", serverURL, token)
	page := email_service.RenderDeepLinkBouncePage(
		fmt.Sprintf("Reset %s password", studioName),
		"Reset your Clustta password",
		"Launching Clustta Desktop to reset your password. If it does not open automatically, click Open in Clustta or copy the code below.",
		deepLink,
		token,
		serverURL,
	)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
}
