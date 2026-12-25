package main

import (
	"clustta/internal/metadata_service"
	"clustta/internal/utils"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func setupStudioDashboardTestDB(t *testing.T) string {
	t.Helper()
	prevConfig := CONFIG
	t.Cleanup(func() { CONFIG = prevConfig })
	CONFIG.StudioUsersDB = filepath.Join(t.TempDir(), "studio_users.db")
	db, err := openStudioDashboardDB()
	if err != nil {
		t.Fatalf("openStudioDashboardDB: %v", err)
	}
	_ = db.Close()
	return CONFIG.StudioUsersDB
}

func withStudioUser(req *http.Request, user UserInfo) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), apiUserContextKey, user))
}

func TestDashboardStudioCapabilitiesAndAuth(t *testing.T) {
	setupStudioDashboardTestDB(t)

	infoReq := httptest.NewRequest(http.MethodGet, "/studio-info", nil)
	infoRR := httptest.NewRecorder()
	GetStudioInfoHandler(infoRR, infoReq)
	if infoRR.Code != http.StatusOK {
		t.Fatalf("studio-info status = %d", infoRR.Code)
	}
	var info StudioInfoResponse
	if err := json.Unmarshal(infoRR.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode studio-info: %v", err)
	}
	if !info.Capabilities.Dashboard.FeedV1 {
		t.Fatal("expected capabilities.dashboard.feed_v1 = true")
	}

	unauthReq := httptest.NewRequest(http.MethodGet, "/api/me/activity", nil)
	unauthRR := httptest.NewRecorder()
	GetStudioActivityHandler(unauthRR, unauthReq)
	if unauthRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRR.Code)
	}
}

func TestDashboardStudioFeedContributionsAndNotifications(t *testing.T) {
	setupStudioDashboardTestDB(t)
	user := UserInfo{Id: "user-1", Email: "u1@example.com"}

	db, err := openStudioDashboardDB()
	if err != nil {
		t.Fatalf("openStudioDashboardDB: %v", err)
	}
	if err := recordStudioDashboardActivity(db, studioActivityItem{
		ID:          "sa-1",
		Type:        "checkpoint.created",
		StudioID:    "private-1",
		StudioName:  "Private Studio",
		ProjectID:   "proj-1",
		ProjectName: "FilmA",
		ActorID:     user.Id,
		ActorName:   "Studio User",
		Summary:     "Checkpointed asset",
		CreatedAt:   "2026-12-16T08:00:00Z",
	}); err != nil {
		t.Fatalf("recordStudioDashboardActivity: %v", err)
	}
	if err := createStudioDashboardNotification(db, user.Id, studioNotificationItem{
		ID:        "sn-1",
		Kind:      "assignment",
		Title:     "Assigned shot_020",
		CreatedAt: "2026-12-16T09:00:00Z",
	}); err != nil {
		t.Fatalf("createStudioDashboardNotification: %v", err)
	}
	_ = db.Close()

	req := withStudioUser(httptest.NewRequest(http.MethodGet, "/api/me/activity", nil), user)
	rr := httptest.NewRecorder()
	GetStudioActivityHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("activity status = %d", rr.Code)
	}

	req = withStudioUser(httptest.NewRequest(http.MethodGet, "/api/me/contributions?year=2026", nil), user)
	rr = httptest.NewRecorder()
	GetStudioContributionsHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("contributions status = %d", rr.Code)
	}
	var contrib studioContributionsResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &contrib)
	if contrib.Total != 1 {
		t.Fatalf("expected total 1, got %+v", contrib)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/me/notifications", GetStudioNotificationsHandler)
	mux.HandleFunc("POST /api/me/notifications/{id}/read", MarkStudioNotificationReadHandler)
	mux.HandleFunc("POST /api/me/notifications/read-all", MarkAllStudioNotificationsReadHandler)

	req = withStudioUser(httptest.NewRequest(http.MethodPost, "/api/me/notifications/sn-1/read", nil), user)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("mark read status = %d", rr.Code)
	}

	req = withStudioUser(httptest.NewRequest(http.MethodGet, "/api/me/notifications?unread_only=true", nil), user)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	var notifResp struct {
		UnreadCount int `json:"unread_count"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &notifResp)
	if notifResp.UnreadCount != 0 {
		t.Fatalf("expected 0 unread, got %d", notifResp.UnreadCount)
	}
}

func TestDashboardStudioRetentionBackfillSubscriptionsAndBot(t *testing.T) {
	dbPath := setupStudioDashboardTestDB(t)
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	if err := ensureStudioDashboardTables(db); err != nil {
		t.Fatalf("ensureStudioDashboardTables: %v", err)
	}

	// 1. Retention pruning
	now := time.Now().UTC()
	oldRead := now.AddDate(0, 0, -45).Format(time.RFC3339)
	oldAct := now.AddDate(0, 0, -100).Format(time.RFC3339)
	db.MustExec(`INSERT INTO user_activity (id, type, studio_id, studio_name, project_id, project_name, actor_id, actor_name, summary, created_at) VALUES ('old-act', 't', '', '', '', '', 'u1', 'U1', 'old', $1)`, oldAct)
	db.MustExec(`INSERT INTO user_notification VALUES ('old-read', 'u1', 'k', 'T', '', '', $1, $1)`, oldRead)
	if err := pruneStudioDashboardRetention(db, now); err != nil {
		t.Fatalf("pruneStudioDashboardRetention: %v", err)
	}
	var remOld int
	_ = db.Get(&remOld, `SELECT COUNT(*) FROM user_activity WHERE id = 'old-act'`)
	if remOld != 0 {
		t.Fatalf("expected old activity pruned, got %d", remOld)
	}

	// 3. .clst backfill using real asset_checkpoint schema with Unix epoch timestamps
	clstPath := filepath.Join(t.TempDir(), "proj.clst")
	pDB, _ := sqlx.Open("sqlite3", clstPath)
	pDB.MustExec(`CREATE TABLE asset_checkpoint (id TEXT PRIMARY KEY, author_id TEXT, created_at INTEGER, trashed INTEGER)`)
	ts1 := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC).Unix()
	ts2 := time.Date(2026, 11, 5, 11, 0, 0, 0, time.UTC).Unix()
	ts3 := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC).Unix()
	pDB.MustExec(`INSERT INTO asset_checkpoint VALUES ('c1', 'u1', $1, 0), ('c2', 'u1', $2, 0), ('c3', 'u1', $3, 1)`, ts1, ts2, ts3)
	_ = pDB.Close()
	written, err := backfillStudioContributionsFromClst(db, "priv", "FilmA", clstPath)
	if err != nil || written != 1 {
		t.Fatalf("backfillStudioContributionsFromClst written=%d err=%v", written, err)
	}
	var dayCount int
	_ = db.Get(&dayCount, `SELECT count FROM user_contribution_daily WHERE user_id = 'u1' AND project_id = 'FilmA' AND day = '2026-11-05'`)
	if dayCount != 2 {
		t.Fatalf("expected backfilled count 2, got %d", dayCount)
	}

	// 4. Asset subscriptions + dispatch excluding actor
	u1 := UserInfo{Id: "u1", Email: "u1@example.com", FirstName: "U", LastName: "One", Username: "u1"}
	u2 := UserInfo{Id: "u2", Email: "u2@example.com", FirstName: "U", LastName: "Two", Username: "u2"}
	if err := ensureStudioProjectRegistry(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO studio_project_user (project_name, user_id, added_at) VALUES ('FilmA', $1, 1)`, u2.Id); err != nil {
		t.Fatalf("register subscribed collaborator: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/me/subscriptions/{project_id}/{asset_id}", SaveStudioAssetSubscriptionHandler)
	mux.HandleFunc("PUT /studio/integrations/{studio_id}/{integration_id}", SaveStudioIntegrationHandler)
	mux.HandleFunc("POST /api/me/notification-channels/{channel}/verify", RequestStudioChannelVerificationHandler)
	mux.HandleFunc("POST /api/me/notification-channels/{channel}/confirm", ConfirmStudioChannelVerificationHandler)
	mux.HandleFunc("GET /api/me/notification-channels", GetStudioNotificationChannelsHandler)

	subReq := withStudioUser(httptest.NewRequest(http.MethodPut, "/api/me/subscriptions/FilmA/asset-1", strings.NewReader(`{"subscribed":true,"muted":false}`)), u2)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, subReq)
	if rr.Code != http.StatusOK {
		t.Fatalf("save subscription status=%d: %s", rr.Code, rr.Body.String())
	}
	dispatchStudioAssetEvent(db, "FilmA", u1.Id, "U One", metadata_service.AssetActivityEvent{
		AssetID: "asset-1", AssetName: "hero", CheckpointID: "cp-9", Summary: "checkpointed hero", Kind: "checkpoint.created", AssigneeIDs: []string{u1.Id},
	})
	var u2Notifs, u1Notifs int
	_ = db.Get(&u2Notifs, `SELECT COUNT(*) FROM user_notification WHERE user_id = $1 AND kind = 'checkpoint.created'`, u2.Id)
	_ = db.Get(&u1Notifs, `SELECT COUNT(*) FROM user_notification WHERE user_id = $1 AND kind = 'checkpoint.created'`, u1.Id)
	if u2Notifs != 1 || u1Notifs != 0 {
		t.Fatalf("expected u2=1 notif u1=0 notifs, got u2=%d u1=%d", u2Notifs, u1Notifs)
	}
	var actionURL, recordedAssetID, recordedCpID string
	_ = db.Get(&actionURL, `SELECT action_url FROM user_notification WHERE user_id = $1 AND kind = 'checkpoint.created'`, u2.Id)
	_ = db.Get(&recordedAssetID, `SELECT asset_id FROM user_activity WHERE actor_id = $1 AND type = 'checkpoint.created' LIMIT 1`, u1.Id)
	_ = db.Get(&recordedCpID, `SELECT checkpoint_id FROM user_activity WHERE actor_id = $1 AND type = 'checkpoint.created' LIMIT 1`, u1.Id)
	if !strings.Contains(actionURL, "asset_id=asset-1") || !strings.Contains(actionURL, "checkpoint_id=cp-9") {
		t.Fatalf("unexpected notification action_url: %q", actionURL)
	}
	if recordedAssetID != "asset-1" || recordedCpID != "cp-9" {
		t.Fatalf("expected recorded asset_id/checkpoint_id, got %q / %q", recordedAssetID, recordedCpID)
	}

	// 5. Studio extension (Discord) + 6-digit Bot DM verification
	CONFIG.Private = true
	CONFIG.IntegrationSecretKey = base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	db.MustExec(`
		CREATE TABLE role (
			id TEXT PRIMARY KEY NOT NULL,
			mtime INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL UNIQUE COLLATE NOCASE
		);
		CREATE TABLE user (
			id TEXT PRIMARY KEY,
			mtime INTEGER NOT NULL DEFAULT 0,
			first_name TEXT NOT NULL,
			last_name TEXT NOT NULL,
			username TEXT NOT NULL UNIQUE COLLATE NOCASE,
			email TEXT NOT NULL UNIQUE COLLATE NOCASE,
			password TEXT NOT NULL,
			last_presence DATETIME DEFAULT CURRENT_TIMESTAMP,
			login_failed_attempts INTEGER NOT NULL DEFAULT 0,
			last_login_failed DATETIME DEFAULT NULL,
			totp_enabled BOOLEAN NOT NULL DEFAULT 0,
			totp_secret TEXT DEFAULT NULL,
			email_otp_enabled BOOLEAN NOT NULL DEFAULT 0,
			email_otp_secret TEXT DEFAULT NULL,
			photo BLOB,
			has_avatar BOOLEAN NOT NULL DEFAULT 0,
			added_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			active BOOLEAN DEFAULT 1,
			is_deleted BOOLEAN DEFAULT 0,
			has_local_password BOOLEAN NOT NULL DEFAULT 1,
			role_id TEXT REFERENCES role(id)
		);
		CREATE TABLE studio_integration_config (
			id TEXT PRIMARY KEY NOT NULL,
			studio_id TEXT NOT NULL DEFAULT '',
			integration_id TEXT NOT NULL,
			api_url TEXT NOT NULL,
			encrypted_credentials TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_validated_at INTEGER,
			last_error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE (studio_id, integration_id)
		);
		INSERT INTO role (id, mtime, name) VALUES ('r-admin', 0, 'admin');
		INSERT INTO user (id, first_name, last_name, username, email, password, role_id) VALUES ('u1', 'U', 'One', 'u1', 'u1@example.com', 'hash', 'r-admin');
	`)
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/users/@me/channels" {
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "dm-77"})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer botSrv.Close()
	prevDiscordBase := studioDispatcher.DiscordAPIBase
	studioDispatcher.DiscordAPIBase = botSrv.URL
	t.Cleanup(func() { studioDispatcher.DiscordAPIBase = prevDiscordBase })

	saveInt := withStudioUser(httptest.NewRequest(http.MethodPut, "/studio/integrations/default/discord", strings.NewReader(`{"api_url":"","email":"bot","password":"discord-bot-tok","enabled":true}`)), u1)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, saveInt)
	if rr.Code != http.StatusOK {
		t.Fatalf("save discord integration status=%d: %s", rr.Code, rr.Body.String())
	}

	verifyReq := withStudioUser(httptest.NewRequest(http.MethodPost, "/api/me/notification-channels/discord/verify", strings.NewReader(`{"external_handle":"987654"}`)), u1)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, verifyReq)
	if rr.Code != http.StatusOK {
		t.Fatalf("verify status=%d: %s", rr.Code, rr.Body.String())
	}

	var storedCode string
	_ = db.Get(&storedCode, `SELECT verification_code FROM user_notification_channel WHERE user_id = $1 AND channel = 'discord'`, u1.Id)
	if len(storedCode) != 6 {
		t.Fatalf("expected 6-digit code, got %q", storedCode)
	}

	confirmReq := withStudioUser(httptest.NewRequest(http.MethodPost, "/api/me/notification-channels/discord/confirm", strings.NewReader(`{"code":"`+storedCode+`"}`)), u1)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, confirmReq)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"verified":true`) {
		t.Fatalf("confirm status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestDashboardAssetAudience(t *testing.T) {

	actor, projectID := "actor", "FilmA"
	setupStudioDashboardTestDB(t)
	db, err := openStudioDashboardDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS "user" (id TEXT PRIMARY KEY, email TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := ensureStudioProjectRegistry(db); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"assigned", "watcher", "muted", "disabled", "unrelated"} {
		if _, err := db.Exec(`INSERT INTO "user" (id, email) VALUES ($1, $1 || '@example.com')`, uid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO studio_project_user (project_name, user_id, added_at) VALUES ($1, $2, 1)`, projectID, uid); err != nil {
			t.Fatal(err)
		}
	}

	for _, sub := range []struct {
		user, project string
		muted         bool
	}{
		{"watcher", projectID, false}, {"muted", projectID, true}, {"disabled", projectID, false},
		{actor, projectID, false}, {"outside", projectID, false}, {"wrong-project", "other-project", false},
	} {
		if _, err := db.Exec(`INSERT INTO asset_subscription (project_id, asset_id, user_id, muted, created_at) VALUES ($1, 'asset', $2, $3, '2026-01-01')`, sub.project, sub.user, sub.muted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO user_notification_channel (user_id, channel, enabled, updated_at) VALUES ('disabled', 'in_app', FALSE, '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	CONFIG.ProjectsDir = t.TempDir()
	projectPath, err := safeProjectPath(CONFIG.ProjectsDir, projectID)
	if err != nil {
		t.Fatal(err)
	}
	projectDB, err := utils.OpenDb(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	defer projectDB.Close()
	if _, err := projectDB.Exec("CREATE TABLE asset (id TEXT PRIMARY KEY, assignee_id TEXT); INSERT INTO asset VALUES ('asset', 'assigned')"); err != nil {
		t.Fatal(err)
	}
	dispatchStudioAssetEvent(db, projectID, actor, "James", metadata_service.AssetActivityEvent{
		AssetID: "asset", AssetName: "Modelling", Kind: "asset.updated", Summary: "assigned Modelling to Sarah",
		AssigneeIDs: []string{"assigned", "muted", actor, "outside"}, AssignedUserID: "assigned", AssignedSummary: "assigned Modelling to you",
	})
	for _, tc := range []struct {
		user                   string
		activity, notification bool
		summary                string
	}{
		{"assigned", true, true, "assigned Modelling to you"},
		{"watcher", true, true, "assigned Modelling to Sarah"},
		{"disabled", true, false, "assigned Modelling to Sarah"},
		{"muted", false, false, ""}, {actor, false, false, ""},
		{"unrelated", false, false, ""}, {"outside", false, false, ""}, {"wrong-project", false, false, ""},
	} {
		t.Run(tc.user, func(t *testing.T) {
			reply := httptest.NewRecorder()
			GetStudioActivityHandler(reply, withStudioUser(httptest.NewRequest(http.MethodGet, "/api/me/activity", nil), UserInfo{Id: tc.user}))
			if reply.Code != http.StatusOK {
				t.Fatalf("activity status %d: %s", reply.Code, reply.Body.String())
			}
			var activity struct {
				Items []studioActivityItem `json:"items"`
			}
			if err := json.Unmarshal(reply.Body.Bytes(), &activity); err != nil {
				t.Fatal(err)
			}
			if (len(activity.Items) == 1) != tc.activity || len(activity.Items) > 1 {
				t.Fatalf("activity = %+v", activity.Items)
			}
			reply = httptest.NewRecorder()
			GetStudioNotificationsHandler(reply, withStudioUser(httptest.NewRequest(http.MethodGet, "/api/me/notifications", nil), UserInfo{Id: tc.user}))
			if reply.Code != http.StatusOK {
				t.Fatalf("notifications status %d: %s", reply.Code, reply.Body.String())
			}
			var notifications struct {
				Items []studioNotificationItem `json:"items"`
			}
			if err := json.Unmarshal(reply.Body.Bytes(), &notifications); err != nil {
				t.Fatal(err)
			}
			if (len(notifications.Items) == 1) != tc.notification || len(notifications.Items) > 1 {
				t.Fatalf("notifications = %+v", notifications.Items)
			}
			if tc.activity && activity.Items[0].Summary != tc.summary {
				t.Fatalf("summary = %q", activity.Items[0].Summary)
			}
			if tc.notification {
				if notifications.Items[0].Body != "James "+tc.summary || activity.Items[0].NotificationID != notifications.Items[0].ID {
					t.Fatalf("unmatched notification: %+v, activity: %+v", notifications.Items[0], activity.Items[0])
				}
			}
		})
	}

	assertActivity := func(userID string, visible bool) {
		t.Helper()
		items, err := loadRelevantStudioActivity(context.Background(), db, userID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if (len(items) == 1) != visible {
			t.Fatalf("user %s: expected visibility %v, got %+v", userID, visible, items)
		}
	}
	if _, err := projectDB.Exec("UPDATE asset SET assignee_id = 'unrelated' WHERE id = 'asset'"); err != nil {
		t.Fatal(err)
	}
	assertActivity("assigned", false)
	assertActivity("unrelated", true)
	// A full page of newer unrelated events must not hide the relevant event.
	if _, err := db.Exec(`
		WITH RECURSIVE counter(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM counter WHERE n < $1
		)
		INSERT INTO user_activity (id, type, studio_id, project_id, asset_id, actor_id, created_at)
		SELECT 'unrelated-' || n, 'asset.updated', $2, $3, 'other-asset', $4, '2099-01-01' FROM counter
	`, maxStudioDashboardLimit, CONFIG.InstallationID, projectID, actor); err != nil {
		t.Fatal(err)
	}
	assertActivity("unrelated", true)
	if _, err := db.Exec("DELETE FROM asset_subscription WHERE project_id = $1 AND user_id = 'watcher'", projectID); err != nil {
		t.Fatal(err)
	}
	assertActivity("watcher", false)
	if _, err := db.Exec("INSERT INTO asset_subscription (project_id, asset_id, user_id, muted, created_at) VALUES ($1, 'asset', 'watcher', FALSE, '2026-01-01')", projectID); err != nil {
		t.Fatal(err)
	}
	assertActivity("watcher", true)
	if _, err := db.Exec("DELETE FROM studio_project_user WHERE project_name = $1 AND user_id = 'watcher'", projectID); err != nil {
		t.Fatal(err)
	}
	assertActivity("watcher", false)
}
