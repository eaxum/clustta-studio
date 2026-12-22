package main

import (
	"clustta/internal/cryptoutil"
	"clustta/internal/email_service"
	"clustta/internal/metadata_service"
	"clustta/internal/notifications"
	"clustta/internal/server/studio_integration_service"
	"clustta/internal/utils"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const (
	defaultStudioDashboardLimit        = 20
	maxStudioDashboardLimit            = 100
	studioReadNotificationTTLDays      = 30
	studioUnreadNotificationTTLDays    = 90
	studioActivityRetentionDays        = 90
	studioMaxNotificationsPerUser      = 200
	studioVerificationCodeTTL          = 15 * time.Minute
	studioDashboardRetentionInterval   = 24 * time.Hour
	defaultStudioNotificationEventMask = "all"
)

type studioActivityItem struct {
	ID             string `db:"id" json:"id"`
	Type           string `db:"type" json:"type"`
	StudioID       string `db:"studio_id" json:"studio_id"`
	StudioName     string `db:"studio_name" json:"studio_name"`
	ProjectID      string `db:"project_id" json:"project_id"`
	ProjectName    string `db:"project_name" json:"project_name"`
	AssetID        string `db:"asset_id" json:"asset_id"`
	CheckpointID   string `db:"checkpoint_id" json:"checkpoint_id"`
	ActorID        string `db:"actor_id" json:"actor_id"`
	ActorName      string `db:"actor_name" json:"actor_name"`
	Summary        string `db:"summary" json:"summary"`
	CreatedAt      string `db:"created_at" json:"created_at"`
	NotificationID string `db:"notification_id" json:"notification_id,omitempty"`
}

type studioContributionDay struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type studioContributionsResponse struct {
	Year          int                     `json:"year"`
	Total         int                     `json:"total"`
	ProjectsCount int                     `json:"projects_count"`
	StudiosCount  int                     `json:"studios_count"`
	Days          []studioContributionDay `json:"days"`
}

type studioNotificationItem struct {
	ID        string `db:"id" json:"id"`
	Kind      string `db:"kind" json:"kind"`
	Title     string `db:"title" json:"title"`
	Body      string `db:"body" json:"body"`
	ActionURL string `db:"action_url" json:"action_url"`
	ReadAt    string `db:"read_at" json:"read_at"`
	CreatedAt string `db:"created_at" json:"created_at"`
}

type studioNotificationChannelView struct {
	UserID         string `db:"user_id" json:"user_id"`
	Channel        string `db:"channel" json:"channel"`
	ExternalHandle string `db:"external_handle" json:"external_handle"`
	Verified       bool   `db:"verified" json:"verified"`
	Enabled        bool   `db:"enabled" json:"enabled"`
	EventMask      string `db:"event_mask" json:"event_mask"`
	UpdatedAt      string `db:"updated_at" json:"updated_at"`
}

type studioAssetSubscriptionView struct {
	ProjectID  string `db:"project_id" json:"project_id"`
	AssetID    string `db:"asset_id" json:"asset_id"`
	UserID     string `db:"user_id" json:"user_id"`
	Subscribed bool   `json:"subscribed"`
	Muted      bool   `db:"muted" json:"muted"`
	CreatedAt  string `db:"created_at" json:"created_at"`
}

var studioDispatcher = notifications.NewDispatcher(func(subject, body, htmlBody, recipientEmail string) error {
	if !email_service.IsConfigured() {
		return errors.New("SMTP mail server is not configured")
	}
	return email_service.SendEmail(subject, body, htmlBody, recipientEmail)
})

func openStudioDashboardDB() (*sqlx.DB, error) {
	if strings.TrimSpace(CONFIG.StudioUsersDB) == "" {
		return nil, errors.New("studio users database is not configured")
	}
	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		return nil, err
	}
	if err := ensureStudioDashboardTables(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func ensureStudioDashboardTables(db *sqlx.DB) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS user_activity (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			studio_id TEXT NOT NULL DEFAULT '',
			studio_name TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			project_name TEXT NOT NULL DEFAULT '',
			asset_id TEXT NOT NULL DEFAULT '',
			checkpoint_id TEXT NOT NULL DEFAULT '',
			actor_id TEXT NOT NULL,
			actor_name TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS user_notification (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			title TEXT NOT NULL,
			body TEXT NOT NULL DEFAULT '',
			action_url TEXT NOT NULL DEFAULT '',
			read_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS user_contribution_daily (
			user_id TEXT NOT NULL,
			studio_id TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			day TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, studio_id, project_id, day)
		)`,
		`CREATE TABLE IF NOT EXISTS user_notification_channel (
			user_id TEXT NOT NULL,
			channel TEXT NOT NULL,
			external_handle TEXT NOT NULL DEFAULT '',
			verified BOOLEAN NOT NULL DEFAULT FALSE,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			event_mask TEXT NOT NULL DEFAULT 'all',
			verification_code TEXT NOT NULL DEFAULT '',
			verification_expires_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (user_id, channel)
		)`,
		`CREATE TABLE IF NOT EXISTS asset_subscription (
			project_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			muted BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TEXT NOT NULL,
			PRIMARY KEY (project_id, asset_id, user_id)
		)`,
	}
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	_, _ = db.Exec(`ALTER TABLE user_activity ADD COLUMN asset_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE user_activity ADD COLUMN checkpoint_id TEXT NOT NULL DEFAULT ''`)
	return nil
}

func parseStudioDashboardLimit(raw string) int {
	if raw == "" {
		return defaultStudioDashboardLimit
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return defaultStudioDashboardLimit
	}
	if parsed > maxStudioDashboardLimit {
		return maxStudioDashboardLimit
	}
	return parsed
}

func studioDayFromRFC3339(ts string) string {
	if len(ts) >= 10 {
		return ts[:10]
	}
	return time.Now().UTC().Format("2006-01-02")
}

func incrementStudioContributionDaily(db sqlx.Execer, userID, studioID, projectID, day string, delta int) error {
	if userID == "" || day == "" || delta == 0 {
		return nil
	}
	_, err := db.Exec(`
		INSERT INTO user_contribution_daily (user_id, studio_id, project_id, day, count)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, studio_id, project_id, day)
		DO UPDATE SET count = user_contribution_daily.count + EXCLUDED.count
	`, userID, studioID, projectID, day, delta)
	return err
}

func upsertStudioContributionDailyExact(db *sqlx.DB, userID, studioID, projectID, day string, count int) error {
	if userID == "" || day == "" || count <= 0 {
		return nil
	}
	_, err := db.Exec(`
		INSERT INTO user_contribution_daily (user_id, studio_id, project_id, day, count)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, studio_id, project_id, day)
		DO UPDATE SET count = EXCLUDED.count
	`, userID, studioID, projectID, day, count)
	return err
}

func recordStudioDashboardActivity(db *sqlx.DB, item studioActivityItem) error {
	if err := ensureStudioDashboardTables(db); err != nil {
		return err
	}
	if item.ID == "" {
		item.ID = uuid.NewString()
	}
	if item.CreatedAt == "" {
		item.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
		INSERT INTO user_activity (
			id, type, studio_id, studio_name, project_id, project_name, asset_id, checkpoint_id, actor_id, actor_name, summary, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`, item.ID, item.Type, item.StudioID, item.StudioName, item.ProjectID, item.ProjectName, item.AssetID, item.CheckpointID, item.ActorID, item.ActorName, item.Summary, item.CreatedAt); err != nil {
		return err
	}
	if err := incrementStudioContributionDaily(tx, item.ActorID, item.StudioID, item.ProjectID, studioDayFromRFC3339(item.CreatedAt), 1); err != nil {
		return err
	}
	return tx.Commit()
}

func createStudioDashboardNotification(db *sqlx.DB, userID string, item studioNotificationItem) error {
	if err := ensureStudioDashboardTables(db); err != nil {
		return err
	}
	if item.ID == "" {
		item.ID = uuid.NewString()
	}
	if item.CreatedAt == "" {
		item.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := db.Exec(`
		INSERT INTO user_notification (id, user_id, kind, title, body, action_url, read_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, item.ID, userID, item.Kind, item.Title, item.Body, item.ActionURL, item.ReadAt, item.CreatedAt)
	return err
}

// pruneStudioDashboardRetention enforces retention TTLs and per-user caps.
func pruneStudioDashboardRetention(db *sqlx.DB, now time.Time) error {
	if err := ensureStudioDashboardTables(db); err != nil {
		return err
	}
	readCutoff := now.UTC().AddDate(0, 0, -studioReadNotificationTTLDays).Format(time.RFC3339)
	unreadCutoff := now.UTC().AddDate(0, 0, -studioUnreadNotificationTTLDays).Format(time.RFC3339)
	activityCutoff := now.UTC().AddDate(0, 0, -studioActivityRetentionDays).Format(time.RFC3339)

	if _, err := db.Exec(`DELETE FROM user_notification WHERE read_at != '' AND read_at < $1`, readCutoff); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM user_notification WHERE read_at = '' AND created_at < $1`, unreadCutoff); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM user_activity WHERE created_at < $1`, activityCutoff); err != nil {
		return err
	}

	var userIDs []string
	if err := db.Select(&userIDs, `
		SELECT user_id FROM user_notification GROUP BY user_id HAVING COUNT(*) > $1
	`, studioMaxNotificationsPerUser); err != nil {
		return err
	}
	for _, uid := range userIDs {
		if _, err := db.Exec(`
			DELETE FROM user_notification
			WHERE user_id = $1 AND id NOT IN (
				SELECT id FROM user_notification WHERE user_id = $2 ORDER BY created_at DESC LIMIT $3
			)
		`, uid, uid, studioMaxNotificationsPerUser); err != nil {
			return err
		}
	}
	return nil
}

func startStudioDashboardRetentionWorker(ctx context.Context) {
	runSweep := func(now time.Time) {
		db, err := openStudioDashboardDB()
		if err != nil {
			log.Printf("studio dashboard retention open error: %v", err)
			return
		}
		defer db.Close()
		if err := pruneStudioDashboardRetention(db, now); err != nil {
			log.Printf("studio dashboard retention sweep error: %v", err)
		}
	}

	go func() {
		runSweep(time.Now().UTC())
		ticker := time.NewTicker(studioDashboardRetentionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				runSweep(now)
			}
		}
	}()
}

// backfillStudioContributionsFromClst aggregates non-trashed checkpoint history from a .clst file.
func backfillStudioContributionsFromClst(db *sqlx.DB, studioID, projectID, clstPath string) (int, error) {
	if err := ensureStudioDashboardTables(db); err != nil {
		return 0, err
	}
	if _, err := os.Stat(clstPath); err != nil {
		return 0, err
	}
	clstDB, err := sqlx.Open("sqlite3", clstPath+"?_busy_timeout=1500&mode=ro")
	if err != nil {
		return 0, err
	}
	defer clstDB.Close()

	type row struct {
		AuthorID string `db:"author_id"`
		Day      string `db:"day"`
		Count    int    `db:"cnt"`
	}
	var rows []row
	if err := clstDB.Select(&rows, `
		SELECT
			author_id,
			CASE
				WHEN typeof(created_at) IN ('integer', 'real') THEN strftime('%Y-%m-%d', created_at, 'unixepoch')
				ELSE substr(created_at, 1, 10)
			END AS day,
			COUNT(*) AS cnt
		FROM asset_checkpoint
		WHERE trashed = 0
			AND author_id != ''
			AND created_at IS NOT NULL
			AND (
				(typeof(created_at) IN ('integer', 'real') AND created_at > 0)
				OR length(created_at) >= 10
			)
		GROUP BY author_id, day
	`); err != nil {
		return 0, err
	}

	written := 0
	for _, r := range rows {
		if r.Day == "" {
			continue
		}
		if err := upsertStudioContributionDailyExact(db, r.AuthorID, studioID, projectID, r.Day, r.Count); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

// AdminBackfillStudioContributionsHandler backfills user_contribution_daily across local .clst files.
func AdminBackfillStudioContributionsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdminUser(w, r, "Only admins can backfill studio contributions"); !ok {
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	entries, err := os.ReadDir(CONFIG.ProjectsDir)
	if err != nil {
		SendErrorResponse(w, "Failed to read projects directory", http.StatusInternalServerError)
		return
	}

	scanned := 0
	rowsWritten := 0
	studioID := CONFIG.InstallationID
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".clst") {
			continue
		}
		projectName := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		clstPath := filepath.Join(CONFIG.ProjectsDir, entry.Name())
		n, err := backfillStudioContributionsFromClst(db, studioID, projectName, clstPath)
		if err != nil {
			log.Printf("studio backfill project=%s failed: %v", projectName, err)
			continue
		}
		scanned++
		rowsWritten += n
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"projects_scanned": scanned,
		"rows_upserted":    rowsWritten,
	})
}

func formatStudioActorName(firstName, lastName, username string) string {
	full := strings.TrimSpace(strings.TrimSpace(firstName) + " " + strings.TrimSpace(lastName))
	if full != "" {
		return full
	}
	if strings.TrimSpace(username) != "" {
		return strings.TrimSpace(username)
	}
	return "Someone"
}

func studioDisplayLabel() string {
	if strings.TrimSpace(CONFIG.ServerName) != "" {
		return strings.TrimSpace(CONFIG.ServerName)
	}
	return "Private Studio"
}

func isStudioChannelEnabledForUser(db *sqlx.DB, userID, channel string) (bool, studioNotificationChannelView) {
	var row studioNotificationChannelView
	err := db.Get(&row, `
		SELECT user_id, channel, external_handle, verified, enabled, event_mask, updated_at
		FROM user_notification_channel
		WHERE user_id = $1 AND channel = $2
	`, userID, channel)
	if err != nil {
		if channel == notifications.ChannelInApp {
			return true, studioNotificationChannelView{UserID: userID, Channel: notifications.ChannelInApp, Verified: true, Enabled: true}
		}
		return false, studioNotificationChannelView{}
	}
	return row.Enabled, row
}

func loadStudioNotificationExtensionConfigs(db *sqlx.DB) map[string]notifications.ChannelConfig {
	configs := make(map[string]notifications.ChannelConfig)
	if CONFIG.IntegrationSecretKey == "" {
		return configs
	}
	masterKey, err := cryptoutil.DecodeKey(CONFIG.IntegrationSecretKey)
	if err != nil {
		return configs
	}
	tx, err := db.Beginx()
	if err != nil {
		return configs
	}
	defer tx.Rollback()

	for _, ch := range []string{notifications.ChannelDiscord, notifications.ChannelSlack, notifications.ChannelEmail} {
		cfg, getErr := studio_integration_service.Get(tx, studioIdSingleTenant, ch)
		if getErr != nil || !cfg.Enabled {
			continue
		}
		creds, decErr := studio_integration_service.DecryptCredentials(cfg, masterKey)
		if decErr != nil {
			continue
		}
		configs[ch] = notifications.ChannelConfig{
			Channel:    ch,
			WebhookURL: cfg.ApiUrl,
			BotToken:   creds.Password,
			Enabled:    cfg.Enabled,
		}
	}
	return configs
}

func resolveStudioAssetRecipients(db *sqlx.DB, projectID, assetID, actorID string, assigneeIDs []string) []string {
	if projectID == "" || assetID == "" {
		return nil
	}
	assignees := make(map[string]bool, len(assigneeIDs))
	for _, uid := range assigneeIDs {
		assignees[strings.TrimSpace(uid)] = true
	}
	var members []struct {
		UserID  string `db:"user_id"`
		Watched bool   `db:"watched"`
	}
	if err := db.Select(&members, `
		SELECT spu.user_id, CASE WHEN sub.user_id IS NOT NULL THEN TRUE ELSE FALSE END AS watched
		FROM studio_project_user spu
		LEFT JOIN asset_subscription sub ON sub.project_id = $1 AND sub.asset_id = $2 AND sub.user_id = spu.user_id
		WHERE spu.project_name = $1 AND spu.user_id <> $3 AND COALESCE(sub.muted, FALSE) = FALSE
	`, projectID, assetID, actorID); err != nil {
		log.Printf("resolve asset recipients: %v", err)
		return nil
	}
	recipients := make([]string, 0, len(members))
	for _, member := range members {
		if member.UserID != "" && (member.Watched || assignees[member.UserID]) {
			recipients = append(recipients, member.UserID)
		}
	}
	return recipients
}

func buildStudioAssetActionURL(studioID, projectID, assetID, checkpointID string) string {
	if projectID == "" || assetID == "" {
		return ""
	}
	params := url.Values{}
	if studioID != "" {
		params.Set("studio_id", studioID)
	}
	params.Set("project_id", projectID)
	params.Set("asset_id", assetID)
	if checkpointID != "" {
		params.Set("checkpoint_id", checkpointID)
	}
	return "clustta://asset?" + params.Encode()
}

func init() {
	metadata_service.RegisterMutationConsumer(func(mutation metadata_service.CommittedMutation) {
		ddb, err := openStudioDashboardDB()
		if err != nil || ddb == nil {
			return
		}
		defer ddb.Close()
		actorName := mutation.ActorName
		if actorName == "" && mutation.ActorID != "" {
			var actor struct {
				FirstName string `db:"first_name"`
				LastName  string `db:"last_name"`
				UserName  string `db:"username"`
			}
			_ = ddb.Get(&actor, `SELECT first_name, last_name, username FROM "user" WHERE id = $1`, mutation.ActorID)
			actorName = formatStudioActorName(actor.FirstName, actor.LastName, actor.UserName)
		}
		for _, event := range mutation.Events {
			dispatchStudioAssetEvent(ddb, mutation.ProjectID, mutation.ActorID, actorName, event)
		}
	})
}

func dispatchStudioAssetEvent(
	db *sqlx.DB,
	projectID, actorID, actorName string,
	event metadata_service.AssetActivityEvent,
) {
	if db == nil {
		return
	}
	if err := ensureStudioDashboardTables(db); err != nil {
		log.Printf("dispatchStudioAssetEvent ensureStudioDashboardTables: %v", err)
		return
	}
	studioID := CONFIG.InstallationID
	studioName := studioDisplayLabel()
	recipientIDs := resolveStudioAssetRecipients(db, projectID, event.AssetID, actorID, event.AssigneeIDs)
	activityID := uuid.NewString()
	if err := recordStudioDashboardActivity(db, studioActivityItem{
		ID:   activityID,
		Type: event.Kind, StudioID: studioID, StudioName: studioName, ProjectID: projectID,
		ProjectName: projectID, AssetID: event.AssetID, CheckpointID: event.CheckpointID,
		ActorID: actorID, ActorName: actorName, Summary: event.Summary,
	}); err != nil {
		log.Printf("record asset activity: %v", err)
		return
	}
	if len(recipientIDs) == 0 {
		return
	}

	actionURL := buildStudioAssetActionURL(studioID, projectID, event.AssetID, event.CheckpointID)
	ev := notifications.Event{
		Type:        event.Kind,
		StudioID:    studioID,
		StudioName:  studioName,
		ProjectID:   projectID,
		ProjectName: projectID,
		AssetID:     event.AssetID,
		AssetName:   event.AssetName,
		ActorID:     actorID,
		ActorName:   actorName,
		Summary:     event.Summary,
		ActionURL:   actionURL,
	}
	studioConfigs := loadStudioNotificationExtensionConfigs(db)

	notifTitle := projectID
	if event.AssetName != "" {
		notifTitle = fmt.Sprintf("%s (%s)", event.AssetName, projectID)
	}
	for _, uid := range recipientIDs {
		summary := event.SummaryFor(uid)
		notifBody := fmt.Sprintf("%s %s", actorName, summary)
		recipientEvent := ev
		recipientEvent.Summary = summary
		if enabled, pref := isStudioChannelEnabledForUser(db, uid, notifications.ChannelInApp); enabled && notifications.EventMaskAllows(pref.EventMask, event.Kind) {
			_ = createStudioDashboardNotification(db, uid, studioNotificationItem{
				ID:        activityNotificationID(activityID, uid),
				Kind:      event.Kind,
				Title:     notifTitle,
				Body:      notifBody,
				ActionURL: actionURL,
			})
		}

		var emailAddr string
		_ = db.Get(&emailAddr, `SELECT email FROM "user" WHERE id = $1`, uid)

		for _, ch := range []string{notifications.ChannelDiscord, notifications.ChannelSlack, notifications.ChannelEmail} {
			cfg, hasStudioCfg := studioConfigs[ch]
			if !hasStudioCfg {
				continue
			}
			enabled, pref := isStudioChannelEnabledForUser(db, uid, ch)
			if !enabled || !notifications.EventMaskAllows(pref.EventMask, event.Kind) {
				continue
			}
			recipient := notifications.RecipientChannel{
				UserID:         uid,
				Email:          emailAddr,
				Channel:        ch,
				ExternalHandle: pref.ExternalHandle,
				Verified:       pref.Verified || ch == notifications.ChannelEmail,
				Enabled:        enabled,
			}
			go func(c notifications.ChannelConfig, r notifications.RecipientChannel, event notifications.Event) {
				if err := studioDispatcher.Deliver(c, r, event); err != nil {
					log.Printf("studio notification deliver channel=%s user=%s err=%v", c.Channel, r.UserID, err)
				}
			}(cfg, recipient, recipientEvent)
		}
	}
}

func randomStudioSixDigitCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()+100000), nil
}

// activityNotificationID links the existing activity and notification records without additional storage.
func activityNotificationID(activityID, userID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("clustta-activity-notification:"+activityID+":"+userID)).String()
}

func loadAssignedActivityAssets(ctx context.Context, projectID, userID string) (map[string]bool, error) {
	path, err := safeProjectPath(CONFIG.ProjectsDir, projectID)
	if err != nil {
		return nil, err
	}
	projectDB, err := utils.OpenDbReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer projectDB.Close()
	var ids []string
	if err := projectDB.SelectContext(ctx, &ids, "SELECT id FROM asset WHERE assignee_id = ?", userID); err != nil {
		return nil, err
	}
	assigned := make(map[string]bool, len(ids))
	for _, id := range ids {
		assigned[id] = true
	}
	return assigned, nil
}

func loadRelevantStudioActivity(ctx context.Context, db *sqlx.DB, userID string, limit int) ([]studioActivityItem, error) {
	if err := ensureStudioProjectRegistry(db); err != nil {
		return nil, err
	}
	type candidate struct {
		studioActivityItem
		Watched bool `db:"watched"`
	}
	batchSize := maxStudioDashboardLimit
	items := make([]studioActivityItem, 0, limit)
	assignments := make(map[string]map[string]bool)
	for offset := 0; len(items) < limit; offset += batchSize {
		var candidates []candidate
		if err := db.SelectContext(ctx, &candidates, `
			SELECT ua.*, CASE WHEN sub.user_id IS NOT NULL THEN TRUE ELSE FALSE END AS watched
			FROM user_activity ua
			JOIN studio_project_user spu ON spu.project_name = ua.project_id AND spu.user_id = $1
			LEFT JOIN asset_subscription sub ON sub.project_id = ua.project_id AND sub.asset_id = ua.asset_id AND sub.user_id = $1
			WHERE ua.actor_id <> $1 AND ua.asset_id <> '' AND COALESCE(sub.muted, FALSE) = FALSE
			ORDER BY ua.created_at DESC, ua.id DESC LIMIT $2 OFFSET $3
		`, userID, batchSize, offset); err != nil {
			return nil, err
		}
		for _, row := range candidates {
			if !row.Watched {
				assigned, loaded := assignments[row.ProjectID]
				if !loaded {
					var err error
					assigned, err = loadAssignedActivityAssets(ctx, row.ProjectID, userID)
					if err != nil {
						log.Printf("load activity assignments project=%s: %v", row.ProjectID, err)
					}
					assignments[row.ProjectID] = assigned
				}
				if !assigned[row.AssetID] {
					continue
				}
			}
			row.NotificationID = activityNotificationID(row.ID, userID)
			items = append(items, row.studioActivityItem)
			if len(items) == limit {
				break
			}
		}
		if len(candidates) < batchSize {
			break
		}
	}
	if err := applyActivityNotificationSummaries(ctx, db, userID, items); err != nil {
		return nil, err
	}
	return items, nil
}

// Reuse the delivered notification summary when one exists for this user.
func applyActivityNotificationSummaries(ctx context.Context, db *sqlx.DB, userID string, items []studioActivityItem) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.NotificationID)
	}
	query, args, err := sqlx.In("SELECT id, body FROM user_notification WHERE user_id = ? AND id IN (?)", userID, ids)
	if err != nil {
		return err
	}
	var notifications []struct {
		ID   string `db:"id"`
		Body string `db:"body"`
	}
	if err := db.SelectContext(ctx, &notifications, db.Rebind(query), args...); err != nil {
		return err
	}
	bodies := make(map[string]string, len(notifications))
	for _, notification := range notifications {
		bodies[notification.ID] = notification.Body
	}
	for index := range items {
		item := &items[index]
		if body, ok := bodies[item.NotificationID]; ok {
			item.Summary = strings.TrimPrefix(body, item.ActorName+" ")
		}
	}
	return nil
}

// GetStudioActivityHandler returns recent activity inside this private studio.
func GetStudioActivityHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	limit := parseStudioDashboardLimit(r.URL.Query().Get("limit"))
	items, err := loadRelevantStudioActivity(r.Context(), db, authUser.Id, limit)
	if err != nil {
		SendErrorResponse(w, "Failed to load activity", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
}

// GetStudioContributionsHandler returns daily activity counts for the authenticated studio user.
func GetStudioContributionsHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	year := time.Now().UTC().Year()
	if rawYear := strings.TrimSpace(r.URL.Query().Get("year")); rawYear != "" {
		if parsed, convErr := strconv.Atoi(rawYear); convErr == nil && parsed >= 2000 && parsed <= 2100 {
			year = parsed
		}
	}

	yearStart := fmt.Sprintf("%04d-01-01", year)
	yearEnd := fmt.Sprintf("%04d-01-01", year+1)

	type contributionRow struct {
		Day       string `db:"day"`
		Count     int    `db:"total_count"`
		ProjectID string `db:"project_id"`
	}
	var rows []contributionRow
	if err := db.Select(&rows, `
		SELECT day, SUM(count) AS total_count, project_id
		FROM user_contribution_daily
		WHERE user_id = $1 AND day >= $2 AND day < $3
		GROUP BY day, project_id
	`, authUser.Id, yearStart, yearEnd); err != nil {
		SendErrorResponse(w, "Failed to load studio contributions", http.StatusInternalServerError)
		return
	}

	dayCounts := make(map[string]int)
	projectSet := make(map[string]struct{})
	total := 0
	for _, row := range rows {
		dayCounts[row.Day] += row.Count
		total += row.Count
		if row.ProjectID != "" {
			projectSet[row.ProjectID] = struct{}{}
		}
	}

	dates := make([]string, 0, len(dayCounts))
	for date := range dayCounts {
		dates = append(dates, date)
	}
	sort.Strings(dates)

	days := make([]studioContributionDay, 0, len(dates))
	for _, date := range dates {
		days = append(days, studioContributionDay{Date: date, Count: dayCounts[date]})
	}

	studiosCount := 0
	if total > 0 {
		studiosCount = 1
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(studioContributionsResponse{
		Year:          year,
		Total:         total,
		ProjectsCount: len(projectSet),
		StudiosCount:  studiosCount,
		Days:          days,
	})
}

// GetStudioNotificationsHandler lists notifications for the authenticated studio user.
func GetStudioNotificationsHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	limit := parseStudioDashboardLimit(r.URL.Query().Get("limit"))
	unreadOnly := strings.EqualFold(r.URL.Query().Get("unread_only"), "true")

	var unreadCount int
	if err := db.Get(&unreadCount, `
		SELECT COUNT(*) FROM user_notification WHERE user_id = $1 AND read_at = ''
	`, authUser.Id); err != nil {
		SendErrorResponse(w, "Failed to count unread notifications", http.StatusInternalServerError)
		return
	}

	query := `
		SELECT id, kind, title, body, action_url, read_at, created_at
		FROM user_notification
		WHERE user_id = $1
	`
	if unreadOnly {
		query += ` AND read_at = ''`
	}
	query += ` ORDER BY created_at DESC LIMIT $2`

	var items []studioNotificationItem
	if err := db.Select(&items, query, authUser.Id, limit); err != nil {
		SendErrorResponse(w, "Failed to load studio notifications", http.StatusInternalServerError)
		return
	}
	if items == nil {
		items = []studioNotificationItem{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"items":        items,
		"unread_count": unreadCount,
	})
}

// MarkStudioNotificationReadHandler marks a single studio notification read.
func MarkStudioNotificationReadHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	notificationID := r.PathValue("id")
	if notificationID == "" {
		SendErrorResponse(w, "Notification id is required", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		UPDATE user_notification SET read_at = $1 WHERE id = $2 AND user_id = $3 AND read_at = ''
	`, now, notificationID, authUser.Id); err != nil {
		SendErrorResponse(w, "Failed to mark notification read", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}

// MarkAllStudioNotificationsReadHandler marks all notifications read for the authenticated studio user.
func MarkAllStudioNotificationsReadHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		UPDATE user_notification SET read_at = $1 WHERE user_id = $2 AND read_at = ''
	`, now, authUser.Id); err != nil {
		SendErrorResponse(w, "Failed to mark notifications read", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}

func isValidStudioNotificationChannel(channel string) bool {
	switch channel {
	case notifications.ChannelInApp, notifications.ChannelDiscord, notifications.ChannelSlack, notifications.ChannelEmail:
		return true
	default:
		return false
	}
}

// GetStudioNotificationChannelsHandler returns channel preferences and defaults for the authenticated user.
func GetStudioNotificationChannelsHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var rows []studioNotificationChannelView
	if err := db.Select(&rows, `
		SELECT user_id, channel, external_handle, verified, enabled, event_mask, updated_at
		FROM user_notification_channel
		WHERE user_id = $1
	`, authUser.Id); err != nil {
		SendErrorResponse(w, "Failed to load notification channels", http.StatusInternalServerError)
		return
	}

	byChannel := make(map[string]studioNotificationChannelView, len(rows))
	for _, row := range rows {
		byChannel[row.Channel] = row
	}

	all := []studioNotificationChannelView{}
	for _, ch := range []string{notifications.ChannelInApp, notifications.ChannelEmail, notifications.ChannelDiscord, notifications.ChannelSlack} {
		if existing, exists := byChannel[ch]; exists {
			all = append(all, existing)
		} else {
			defaultHandle := ""
			if ch == notifications.ChannelEmail {
				defaultHandle = authUser.Email
			}
			all = append(all, studioNotificationChannelView{
				UserID:         authUser.Id,
				Channel:        ch,
				ExternalHandle: defaultHandle,
				Verified:       ch == notifications.ChannelInApp || ch == notifications.ChannelEmail,
				Enabled:        ch == notifications.ChannelInApp,
				EventMask:      defaultStudioNotificationEventMask,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": all})
}

// SaveStudioNotificationChannelHandler saves handle/enabled settings for a channel.
func SaveStudioNotificationChannelHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	channel := strings.TrimSpace(r.PathValue("channel"))
	if !isValidStudioNotificationChannel(channel) {
		SendErrorResponse(w, "Unsupported notification channel", http.StatusBadRequest)
		return
	}

	var payload struct {
		ExternalHandle string `json:"external_handle"`
		Enabled        bool   `json:"enabled"`
		EventMask      string `json:"event_mask"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(payload.EventMask) == "" {
		payload.EventMask = defaultStudioNotificationEventMask
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	handle := strings.TrimSpace(payload.ExternalHandle)
	if channel == notifications.ChannelEmail && handle == "" {
		handle = authUser.Email
	}
	verified := channel == notifications.ChannelInApp || channel == notifications.ChannelEmail
	var existing struct {
		ExternalHandle string `db:"external_handle"`
		Verified       bool   `db:"verified"`
	}
	if getErr := db.Get(&existing, `
		SELECT external_handle, verified FROM user_notification_channel WHERE user_id = $1 AND channel = $2
	`, authUser.Id, channel); getErr == nil {
		if existing.ExternalHandle == handle && existing.Verified {
			verified = true
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		INSERT INTO user_notification_channel (user_id, channel, external_handle, verified, enabled, event_mask, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (user_id, channel)
		DO UPDATE SET external_handle = EXCLUDED.external_handle, verified = EXCLUDED.verified,
		              enabled = EXCLUDED.enabled, event_mask = EXCLUDED.event_mask, updated_at = EXCLUDED.updated_at
	`, authUser.Id, channel, handle, verified, payload.Enabled, payload.EventMask, now); err != nil {
		SendErrorResponse(w, "Failed to save channel preferences", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(studioNotificationChannelView{
		UserID:         authUser.Id,
		Channel:        channel,
		ExternalHandle: handle,
		Verified:       verified,
		Enabled:        payload.Enabled,
		EventMask:      payload.EventMask,
		UpdatedAt:      now,
	})
}

// RequestStudioChannelVerificationHandler sends a 6-digit Studio Bot DM code to verify Discord/Slack.
func RequestStudioChannelVerificationHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	channel := strings.TrimSpace(r.PathValue("channel"))
	if channel != notifications.ChannelDiscord && channel != notifications.ChannelSlack {
		SendErrorResponse(w, "Verification is only required for discord or slack", http.StatusBadRequest)
		return
	}

	var payload struct {
		ExternalHandle string `json:"external_handle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	handle := strings.TrimSpace(payload.ExternalHandle)
	if handle == "" {
		SendErrorResponse(w, "external_handle is required", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	cfgs := loadStudioNotificationExtensionConfigs(db)
	botCfg, okBot := cfgs[channel]
	if !okBot || botCfg.BotToken == "" {
		SendErrorResponse(w, "No studio bot token configured for "+channel, http.StatusBadRequest)
		return
	}

	if channel == notifications.ChannelDiscord {
		resolvedID, resErr := studioDispatcher.ResolveDiscordUserID(botCfg.BotToken, handle)
		if resErr != nil {
			SendErrorResponse(w, resErr.Error(), http.StatusBadRequest)
			return
		}
		handle = resolvedID
	}

	code, err := randomStudioSixDigitCode()
	if err != nil {
		SendErrorResponse(w, "Failed to generate verification code", http.StatusInternalServerError)
		return
	}
	expiresAt := time.Now().UTC().Add(studioVerificationCodeTTL).Format(time.RFC3339)
	now := time.Now().UTC().Format(time.RFC3339)

	if err := studioDispatcher.SendVerificationCode(botCfg, handle, code); err != nil {
		SendErrorResponse(w, "Failed to send verification code: "+err.Error(), http.StatusBadGateway)
		return
	}

	if _, err := db.Exec(`
		INSERT INTO user_notification_channel (
			user_id, channel, external_handle, verified, enabled, event_mask, verification_code, verification_expires_at, updated_at
		) VALUES ($1, $2, $3, FALSE, TRUE, 'all', $4, $5, $6)
		ON CONFLICT (user_id, channel)
		DO UPDATE SET external_handle = EXCLUDED.external_handle, verified = FALSE,
		              verification_code = EXCLUDED.verification_code,
		              verification_expires_at = EXCLUDED.verification_expires_at,
		              updated_at = EXCLUDED.updated_at
	`, authUser.Id, channel, handle, code, expiresAt, now); err != nil {
		SendErrorResponse(w, "Failed to store verification code", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "delivery_status": "sent"})
}

// ConfirmStudioChannelVerificationHandler verifies a 6-digit Studio Bot code.
func ConfirmStudioChannelVerificationHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	channel := strings.TrimSpace(r.PathValue("channel"))
	if channel != notifications.ChannelDiscord && channel != notifications.ChannelSlack {
		SendErrorResponse(w, "Unsupported verification channel", http.StatusBadRequest)
		return
	}

	var payload struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	code := strings.TrimSpace(payload.Code)
	if code == "" {
		SendErrorResponse(w, "code is required", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var stored struct {
		ExternalHandle string `db:"external_handle"`
		Code           string `db:"verification_code"`
		ExpiresAt      string `db:"verification_expires_at"`
	}
	if err := db.Get(&stored, `
		SELECT external_handle, verification_code, verification_expires_at
		FROM user_notification_channel
		WHERE user_id = $1 AND channel = $2
	`, authUser.Id, channel); err != nil {
		SendErrorResponse(w, "No pending verification found", http.StatusNotFound)
		return
	}
	if stored.Code == "" || stored.Code != code {
		SendErrorResponse(w, "Invalid verification code", http.StatusBadRequest)
		return
	}
	if exp, err := time.Parse(time.RFC3339, stored.ExpiresAt); err == nil && time.Now().UTC().After(exp) {
		SendErrorResponse(w, "Verification code has expired", http.StatusBadRequest)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		UPDATE user_notification_channel
		SET verified = TRUE, enabled = TRUE, verification_code = '', verification_expires_at = '', updated_at = $1
		WHERE user_id = $2 AND channel = $3
	`, now, authUser.Id, channel); err != nil {
		SendErrorResponse(w, "Failed to confirm verification", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(studioNotificationChannelView{
		UserID:         authUser.Id,
		Channel:        channel,
		ExternalHandle: stored.ExternalHandle,
		Verified:       true,
		Enabled:        true,
		EventMask:      defaultStudioNotificationEventMask,
		UpdatedAt:      now,
	})
}

// GetStudioAssetSubscriptionHandler returns watch/mute state for an asset.
func GetStudioAssetSubscriptionHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	projectID := strings.TrimSpace(r.PathValue("project_id"))
	assetID := strings.TrimSpace(r.PathValue("asset_id"))
	if projectID == "" || assetID == "" {
		SendErrorResponse(w, "project_id and asset_id are required", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	var row studioAssetSubscriptionView
	err = db.Get(&row, `
		SELECT project_id, asset_id, user_id, muted, created_at
		FROM asset_subscription
		WHERE project_id = $1 AND asset_id = $2 AND user_id = $3
	`, projectID, assetID, authUser.Id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(studioAssetSubscriptionView{
				ProjectID:  projectID,
				AssetID:    assetID,
				UserID:     authUser.Id,
				Subscribed: false,
				Muted:      false,
			})
			return
		}
		SendErrorResponse(w, "Failed to load subscription", http.StatusInternalServerError)
		return
	}
	row.Subscribed = !row.Muted
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(row)
}

// SaveStudioAssetSubscriptionHandler creates or updates an explicit watch/mute override.
func SaveStudioAssetSubscriptionHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	projectID := strings.TrimSpace(r.PathValue("project_id"))
	assetID := strings.TrimSpace(r.PathValue("asset_id"))
	if projectID == "" || assetID == "" {
		SendErrorResponse(w, "project_id and asset_id are required", http.StatusBadRequest)
		return
	}

	var payload struct {
		Subscribed bool `json:"subscribed"`
		Muted      bool `json:"muted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		SendErrorResponse(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	if !payload.Subscribed && !payload.Muted {
		_, _ = db.Exec(`DELETE FROM asset_subscription WHERE project_id = $1 AND asset_id = $2 AND user_id = $3`, projectID, assetID, authUser.Id)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(studioAssetSubscriptionView{ProjectID: projectID, AssetID: assetID, UserID: authUser.Id})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		INSERT INTO asset_subscription (project_id, asset_id, user_id, muted, created_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (project_id, asset_id, user_id)
		DO UPDATE SET muted = EXCLUDED.muted
	`, projectID, assetID, authUser.Id, payload.Muted, now); err != nil {
		SendErrorResponse(w, "Failed to save subscription", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(studioAssetSubscriptionView{
		ProjectID:  projectID,
		AssetID:    assetID,
		UserID:     authUser.Id,
		Subscribed: !payload.Muted,
		Muted:      payload.Muted,
		CreatedAt:  now,
	})
}

// DeleteStudioAssetSubscriptionHandler removes an asset subscription row.
func DeleteStudioAssetSubscriptionHandler(w http.ResponseWriter, r *http.Request) {
	authUser, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "Not authenticated", http.StatusUnauthorized)
		return
	}
	projectID := strings.TrimSpace(r.PathValue("project_id"))
	assetID := strings.TrimSpace(r.PathValue("asset_id"))
	if projectID == "" || assetID == "" {
		SendErrorResponse(w, "project_id and asset_id are required", http.StatusBadRequest)
		return
	}

	db, err := openStudioDashboardDB()
	if err != nil {
		SendErrorResponse(w, "Failed to open studio database", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	_, _ = db.Exec(`DELETE FROM asset_subscription WHERE project_id = $1 AND asset_id = $2 AND user_id = $3`, projectID, assetID, authUser.Id)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}
