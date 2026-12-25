package main

import (
	"clustta/internal/utils"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

const (
	studioLogoConfigKey              = "studio_logo"
	studioLogoMTimeConfigKey         = "studio_logo_mtime"
	studioLogoMultipartOverheadBytes = 1024
	ensureStudioConfigTableSQL       = `
		CREATE TABLE IF NOT EXISTS config (
			name TEXT PRIMARY KEY NOT NULL COLLATE NOCASE,
			value CLOB,
			mtime INTEGER NOT NULL,
			CHECK( typeof(name)='text' AND length(name)>=1)
		)
	`
)

type studioLogoMetaResponse struct {
	HasLogo   bool  `json:"has_logo"`
	LogoMTime int64 `json:"logo_mtime"`
}

func matchesETag(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "*" || trimmed == etag || trimmed == "W/"+etag {
			return true
		}
	}
	return false
}

func isMissingConfigTableErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table: config")
}

func getStudioLogoMeta(dbPath string) (bool, int64, error) {
	if dbPath == "" || !utils.FileExists(dbPath) {
		return false, 0, nil
	}
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		return false, 0, err
	}
	defer db.Close()

	var mtimeRaw string
	err = db.Get(&mtimeRaw, "SELECT value FROM config WHERE name = ?", studioLogoMTimeConfigKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingConfigTableErr(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	mtime, err := strconv.ParseInt(strings.TrimSpace(mtimeRaw), 10, 64)
	if err != nil || mtime <= 0 {
		return false, 0, nil
	}

	var exists int
	err = db.Get(&exists, "SELECT COUNT(*) FROM config WHERE name = ? AND length(value) > 0", studioLogoConfigKey)
	if err != nil {
		if isMissingConfigTableErr(err) {
			return false, 0, nil
		}
		return false, 0, err
	}
	return exists > 0, mtime, nil
}

func getStudioLogo(dbPath string) ([]byte, int64, error) {
	if dbPath == "" || !utils.FileExists(dbPath) {
		return nil, 0, nil
	}
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		return nil, 0, err
	}
	defer db.Close()

	var encoded string
	err = db.Get(&encoded, "SELECT value FROM config WHERE name = ?", studioLogoConfigKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingConfigTableErr(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	if strings.TrimSpace(encoded) == "" {
		return nil, 0, nil
	}

	pngBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, 0, err
	}

	var mtimeRaw string
	err = db.Get(&mtimeRaw, "SELECT value FROM config WHERE name = ?", studioLogoMTimeConfigKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	mtime, _ := strconv.ParseInt(strings.TrimSpace(mtimeRaw), 10, 64)
	return pngBytes, mtime, nil
}

func setStudioLogo(dbPath string, pngBytes []byte, mtime int64) error {
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(ensureStudioConfigTableSQL); err != nil {
		return err
	}

	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	mtimeStr := strconv.FormatInt(mtime, 10)

	upsert := `
		INSERT INTO config (name, value, mtime)
		VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, mtime = EXCLUDED.mtime
	`
	if _, err := tx.Exec(upsert, studioLogoConfigKey, encoded, mtime); err != nil {
		return err
	}
	if _, err := tx.Exec(upsert, studioLogoMTimeConfigKey, mtimeStr, mtime); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteStudioLogo(dbPath string) error {
	db, err := sqlx.Open("sqlite3", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(ensureStudioConfigTableSQL); err != nil {
		return err
	}

	if _, err := tx.Exec("DELETE FROM config WHERE name = ?", studioLogoConfigKey); err != nil {
		return err
	}
	mtime := utils.GetEpochTime()
	upsert := `
		INSERT INTO config (name, value, mtime)
		VALUES (?, '0', ?)
		ON CONFLICT (name) DO UPDATE SET value = '0', mtime = EXCLUDED.mtime
	`
	if _, err := tx.Exec(upsert, studioLogoMTimeConfigKey, mtime); err != nil {
		return err
	}
	return tx.Commit()
}

// GetStudioLogoHandler serves the normalized PNG studio logo without auth
// so the private studio login/welcome screen can display it before sign-in.
func GetStudioLogoHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	logo, logoMTime, err := getStudioLogo(CONFIG.StudioUsersDB)
	if err != nil {
		log.Printf("[GetStudioLogo] failed to load logo: %v", err)
		SendErrorResponse(w, "Error loading studio logo", http.StatusInternalServerError)
		return
	}
	if len(logo) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	etag := fmt.Sprintf("\"%d\"", logoMTime)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if matchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(logo)
}

// UploadStudioLogoHandler validates, resizes, and persists the studio logo (admin only).
func UploadStudioLogoHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := requireAdminUser(w, r, "Only admins can update the studio logo"); !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, utils.MaxStudioLogoUploadBytes+studioLogoMultipartOverheadBytes)
	if err := r.ParseMultipartForm(utils.MaxStudioLogoUploadBytes); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			SendErrorResponse(w, "Logo exceeds 5 MB limit", http.StatusRequestEntityTooLarge)
			return
		}
		SendErrorResponse(w, "Invalid upload payload", http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("logo")
	if err != nil {
		SendErrorResponse(w, "logo file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(file, utils.MaxStudioLogoUploadBytes+1))
	if err != nil {
		SendErrorResponse(w, "Error reading logo file", http.StatusInternalServerError)
		return
	}
	if len(rawBytes) > utils.MaxStudioLogoUploadBytes {
		SendErrorResponse(w, "Logo exceeds 5 MB limit", http.StatusRequestEntityTooLarge)
		return
	}

	normalized, err := utils.NormalizeStudioLogo(rawBytes)
	if err != nil {
		SendErrorResponse(w, err.Error(), http.StatusBadRequest)
		return
	}

	_, existingMTime, err := getStudioLogoMeta(CONFIG.StudioUsersDB)
	if err != nil {
		log.Printf("[UploadStudioLogo] failed to read logo meta: %v", err)
		SendErrorResponse(w, "Error updating studio logo", http.StatusInternalServerError)
		return
	}
	mtime := utils.GetEpochTime()
	if mtime <= existingMTime {
		mtime = existingMTime + 1
	}

	if err := setStudioLogo(CONFIG.StudioUsersDB, normalized, mtime); err != nil {
		log.Printf("[UploadStudioLogo] failed to save logo: %v", err)
		SendErrorResponse(w, "Error saving studio logo", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(studioLogoMetaResponse{HasLogo: true, LogoMTime: mtime})
}

// DeleteStudioLogoHandler removes the studio logo idempotently (admin only).
func DeleteStudioLogoHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := requireAdminUser(w, r, "Only admins can remove the studio logo"); !ok {
		return
	}

	if err := deleteStudioLogo(CONFIG.StudioUsersDB); err != nil {
		log.Printf("[DeleteStudioLogo] failed to remove logo: %v", err)
		SendErrorResponse(w, "Error removing studio logo", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(studioLogoMetaResponse{HasLogo: false, LogoMTime: 0})
}
