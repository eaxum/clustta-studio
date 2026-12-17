package main

import (
	"clustta/internal/chunk_service"
	"clustta/internal/constants"
	"clustta/internal/repository"
	"clustta/internal/utils"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
)

const (
	maxProjectRegistryWorkers = 6
	projectFileExtension      = ".clst"
)

type studioProjectSnapshot struct {
	ID          string
	ProjectName string
	Version     string
	Icon        string
	PreviewID   string
	IsClosed    bool
	SyncToken   string
	StorageMode string
	FileMtime   int64
	UserIDs     []string
}

func studioUsersDBPath() string {
	if path := strings.TrimSpace(CONFIG.StudioUsersDB); path != "" {
		return path
	}
	return strings.TrimSpace(constants.StudioUsersDBPath)
}

func openStudioProjectRegistryDB() (*sqlx.DB, error) {
	dbPath := studioUsersDBPath()
	if dbPath == "" {
		return nil, errors.New("studio users database is not configured")
	}
	db, err := sqlx.Open("sqlite3", dbPath+"?_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	if err := ensureStudioProjectRegistry(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func ensureStudioProjectRegistry(db *sqlx.DB) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS studio_project (
			id TEXT PRIMARY KEY NOT NULL,
			project_name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			version TEXT NOT NULL DEFAULT '',
			icon TEXT NOT NULL DEFAULT '',
			preview_id TEXT NOT NULL DEFAULT '',
			is_closed INTEGER NOT NULL DEFAULT 0,
			sync_token TEXT NOT NULL DEFAULT '',
			storage_mode TEXT NOT NULL DEFAULT '',
			file_mtime INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS studio_project_user (
			project_name TEXT NOT NULL COLLATE NOCASE,
			user_id TEXT NOT NULL REFERENCES user(id) ON DELETE CASCADE,
			added_at INTEGER NOT NULL,
			PRIMARY KEY (project_name, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_studio_project_user_user_id ON studio_project_user(user_id)`,
	}
	for _, query := range queries {
		if _, err := db.Exec(query); err != nil {
			return err
		}
	}
	return nil
}

func readProjectRegistrySnapshot(projectPath string) (studioProjectSnapshot, error) {
	info, err := os.Stat(projectPath)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	if info.IsDir() || info.Size() == 0 {
		return studioProjectSnapshot{}, errors.New("empty project database")
	}

	db, err := utils.OpenDbReadOnly(projectPath)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	defer tx.Rollback()

	projectID, err := utils.GetProjectId(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	projectName := strings.TrimSuffix(filepath.Base(projectPath), filepath.Ext(projectPath))
	projectVersion, err := utils.GetProjectVersion(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	isClosed, err := utils.GetIsClosed(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	previewID, err := repository.GetProjectPreviewHash(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	icon, err := utils.GetProjectIcon(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	syncToken, err := utils.GetProjectSyncToken(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}
	storageMode, err := chunk_service.GetProjectStorageMode(tx)
	if err != nil {
		return studioProjectSnapshot{}, err
	}

	var userIDs []string
	if err := tx.Select(&userIDs, `SELECT id FROM user`); err != nil {
		return studioProjectSnapshot{}, err
	}

	return studioProjectSnapshot{
		ID:          projectID,
		ProjectName: projectName,
		Version:     projectVersion,
		Icon:        icon,
		PreviewID:   previewID,
		IsClosed:    isClosed,
		SyncToken:   syncToken,
		StorageMode: storageMode,
		FileMtime:   info.ModTime().UnixNano(),
		UserIDs:     userIDs,
	}, nil
}

func upsertProjectSnapshotTx(tx *sqlx.Tx, snap studioProjectSnapshot) error {
	now := time.Now().Unix()
	isClosedInt := 0
	if snap.IsClosed {
		isClosedInt = 1
	}

	if _, err := tx.Exec(`DELETE FROM studio_project WHERE project_name = ? AND id != ?`, snap.ProjectName, snap.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO studio_project (
			id, project_name, version, icon, preview_id, is_closed, sync_token, storage_mode, file_mtime, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			project_name = excluded.project_name,
			version = excluded.version,
			icon = excluded.icon,
			preview_id = excluded.preview_id,
			is_closed = excluded.is_closed,
			sync_token = excluded.sync_token,
			storage_mode = excluded.storage_mode,
			file_mtime = excluded.file_mtime,
			updated_at = excluded.updated_at
	`, snap.ID, snap.ProjectName, snap.Version, snap.Icon, snap.PreviewID, isClosedInt, snap.SyncToken, snap.StorageMode, snap.FileMtime, now); err != nil {
		return err
	}

	if _, err := tx.Exec(`DELETE FROM studio_project_user WHERE project_name = ?`, snap.ProjectName); err != nil {
		return err
	}
	for _, userID := range snap.UserIDs {
		if strings.TrimSpace(userID) == "" {
			continue
		}
		if _, err := tx.Exec(`
			INSERT OR IGNORE INTO studio_project_user (project_name, user_id, added_at)
			VALUES (?, ?, ?)
		`, snap.ProjectName, userID, now); err != nil {
			return err
		}
	}
	return nil
}

// backfillStudioProjectRegistry reconciles .clst files in projectsDir against studio_project.
func backfillStudioProjectRegistry(projectsDir string) error {
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return err
	}
	defer db.Close()

	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	type existingRow struct {
		ProjectName string `db:"project_name"`
		FileMtime   int64  `db:"file_mtime"`
	}
	var existing []existingRow
	if err := db.Select(&existing, `SELECT project_name, file_mtime FROM studio_project`); err != nil {
		return err
	}
	existingMtime := make(map[string]int64, len(existing))
	for _, row := range existing {
		existingMtime[strings.ToLower(row.ProjectName)] = row.FileMtime
	}

	diskNames := make(map[string]bool)
	var toInspect []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), projectFileExtension) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.Size() == 0 {
			continue
		}
		projectName := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		diskNames[strings.ToLower(projectName)] = true

		mtime := info.ModTime().UnixNano()
		if prev, ok := existingMtime[strings.ToLower(projectName)]; ok && prev == mtime {
			continue
		}
		toInspect = append(toInspect, filepath.Join(projectsDir, entry.Name()))
	}

	snapshots := inspectProjectsConcurrently(toInspect)

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, snap := range snapshots {
		if err := upsertProjectSnapshotTx(tx, snap); err != nil {
			return err
		}
	}

	for _, row := range existing {
		if !diskNames[strings.ToLower(row.ProjectName)] {
			if _, err := tx.Exec(`DELETE FROM studio_project WHERE project_name = ?`, row.ProjectName); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM studio_project_user WHERE project_name = ?`, row.ProjectName); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

func inspectProjectsConcurrently(paths []string) []studioProjectSnapshot {
	if len(paths) == 0 {
		return nil
	}

	workers := runtime.NumCPU()
	if workers > maxProjectRegistryWorkers {
		workers = maxProjectRegistryWorkers
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(paths) {
		workers = len(paths)
	}

	jobs := make(chan string, len(paths))
	for _, path := range paths {
		jobs <- path
	}
	close(jobs)

	var (
		mu        sync.Mutex
		snapshots = make([]studioProjectSnapshot, 0, len(paths))
		wg        sync.WaitGroup
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for projectPath := range jobs {
				snap, err := readProjectRegistrySnapshot(projectPath)
				if err != nil {
					log.Printf("Skipping project registry inspect for %q: %v", projectPath, err)
					continue
				}
				mu.Lock()
				snapshots = append(snapshots, snap)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return snapshots
}

// syncStudioProjectIndexFromFile updates studio_project and studio_project_user for one .clst file.
func syncStudioProjectIndexFromFile(projectPath string) error {
	if studioUsersDBPath() == "" {
		return nil
	}
	snap, err := readProjectRegistrySnapshot(projectPath)
	if err != nil {
		return err
	}
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := upsertProjectSnapshotTx(tx, snap); err != nil {
		return err
	}
	return tx.Commit()
}

func renameStudioProjectInIndex(oldName, newName, newProjectPath string) error {
	if studioUsersDBPath() == "" {
		return nil
	}
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM studio_project WHERE project_name = ?`, oldName); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM studio_project_user WHERE project_name = ?`, oldName); err != nil {
		return err
	}
	if snap, readErr := readProjectRegistrySnapshot(newProjectPath); readErr == nil {
		snap.ProjectName = newName
		if err := upsertProjectSnapshotTx(tx, snap); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func deleteStudioProjectFromIndex(projectName string) error {
	if studioUsersDBPath() == "" {
		return nil
	}
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM studio_project WHERE project_name = ?`, projectName); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM studio_project_user WHERE project_name = ?`, projectName); err != nil {
		return err
	}
	return tx.Commit()
}

func updateStudioProjectStorageModeInIndex(projectName, storageMode string) error {
	if studioUsersDBPath() == "" || strings.TrimSpace(storageMode) == "" {
		return nil
	}
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(`
		UPDATE studio_project
		SET storage_mode = ?, updated_at = ?
		WHERE project_name = ? AND storage_mode != ?
	`, storageMode, time.Now().Unix(), projectName, storageMode)
	return err
}

func listStudioProjectsForUser(userID string) ([]repository.ProjectInfo, error) {
	db, err := openStudioProjectRegistryDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	type row struct {
		ID          string `db:"id"`
		ProjectName string `db:"project_name"`
		Version     string `db:"version"`
		Icon        string `db:"icon"`
		PreviewID   string `db:"preview_id"`
		IsClosed    int    `db:"is_closed"`
		SyncToken   string `db:"sync_token"`
		StorageMode string `db:"storage_mode"`
	}

	var rows []row
	err = db.Select(&rows, `
		SELECT sp.id, sp.project_name, sp.version, sp.icon, sp.preview_id, sp.is_closed, sp.sync_token, sp.storage_mode
		FROM studio_project sp
		JOIN studio_project_user spu ON sp.project_name = spu.project_name
		WHERE spu.user_id = ?
		ORDER BY sp.project_name COLLATE NOCASE ASC
	`, userID)
	if err != nil {
		return nil, err
	}

	projects := make([]repository.ProjectInfo, 0, len(rows))
	for _, r := range rows {
		projects = append(projects, repository.ProjectInfo{
			Id:          r.ID,
			SyncToken:   r.SyncToken,
			PreviewId:   r.PreviewID,
			Name:        r.ProjectName,
			Icon:        r.Icon,
			Version:     r.Version,
			Uri:         filepath.Join(CONFIG.ProjectsDir, r.ProjectName+projectFileExtension),
			Status:      "normal",
			IsClosed:    r.IsClosed != 0,
			StorageMode: r.StorageMode,
		})
	}
	return projects, nil
}

func listStudioProjectsDirectFallback(projectsDir, userID string) ([]repository.ProjectInfo, error) {
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil, err
	}

	var paths []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), projectFileExtension) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.Size() == 0 {
			continue
		}
		paths = append(paths, filepath.Join(projectsDir, entry.Name()))
	}

	snapshots := inspectProjectsConcurrently(paths)
	projects := make([]repository.ProjectInfo, 0, len(snapshots))
	for _, snap := range snapshots {
		isMember := false
		for _, memberID := range snap.UserIDs {
			if memberID == userID {
				isMember = true
				break
			}
		}
		if !isMember {
			continue
		}
		projects = append(projects, repository.ProjectInfo{
			Id:          snap.ID,
			SyncToken:   snap.SyncToken,
			PreviewId:   snap.PreviewID,
			Name:        snap.ProjectName,
			Icon:        snap.Icon,
			Version:     snap.Version,
			Uri:         filepath.Join(projectsDir, snap.ProjectName+projectFileExtension),
			Status:      "normal",
			IsClosed:    snap.IsClosed,
			StorageMode: snap.StorageMode,
		})
	}
	return projects, nil
}
