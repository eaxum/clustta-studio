package main

import (
	"clustta/internal/auth_service"
	"clustta/internal/repository"
	"clustta/internal/studio_users_service"
	"clustta/internal/utils"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func setupStudioProjectRegistryTestEnv(t *testing.T) (string, string) {
	t.Helper()
	prevConfig := CONFIG
	t.Cleanup(func() { CONFIG = prevConfig })

	root := t.TempDir()
	CONFIG.ProjectsDir = filepath.Join(root, "projects")
	CONFIG.StudioUsersDB = filepath.Join(root, "studio_users.db")
	if err := os.MkdirAll(CONFIG.ProjectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := studio_users_service.InitDB(CONFIG.StudioUsersDB); err != nil {
		t.Fatalf("studio_users_service.InitDB: %v", err)
	}
	return CONFIG.ProjectsDir, CONFIG.StudioUsersDB
}

func seedStudioProjectFile(t *testing.T, projectsDir, name, icon string, users ...auth_service.User) string {
	t.Helper()
	projectPath := filepath.Join(projectsDir, name+".clst")
	db, err := utils.OpenDb(projectPath)
	if err != nil {
		t.Fatalf("OpenDb(%s): %v", name, err)
	}
	defer db.Close()

	if _, err := db.Exec(repository.ProjectSchema); err != nil {
		t.Fatalf("exec ProjectSchema(%s): %v", name, err)
	}

	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT OR REPLACE INTO config (name, value, mtime) VALUES ('project_id', ?, 1)`, "proj-"+name); err != nil {
		t.Fatal(err)
	}
	if err := utils.SetProjectVersion(tx, "2.4"); err != nil {
		t.Fatal(err)
	}
	if err := utils.SetProjectName(tx, name); err != nil {
		t.Fatal(err)
	}
	if icon != "" {
		if err := utils.SetProjectIcon(tx, icon); err != nil {
			t.Fatal(err)
		}
	}
	if err := utils.SetIsClosed(tx, false); err != nil {
		t.Fatal(err)
	}
	if err := utils.SetProjectSyncToken(tx, "sync-"+name); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO role (id, mtime, name) VALUES ('role-artist', 1, 'Artist')`); err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if _, err := repository.AddKnownUser(tx, u.Id, u.Email, u.Username, u.FirstName, u.LastName, "role-artist", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return projectPath
}

func TestBackfillAndListStudioProjectsFromRegistry(t *testing.T) {
	projectsDir, _ := setupStudioProjectRegistryTestEnv(t)

	user1 := auth_service.User{Id: "user-1", Email: "u1@example.com", Username: "u1", FirstName: "One", LastName: "User"}
	user2 := auth_service.User{Id: "user-2", Email: "u2@example.com", Username: "u2", FirstName: "Two", LastName: "User"}

	alphaPath := seedStudioProjectFile(t, projectsDir, "Alpha", "film", user1, user2)
	betaPath := seedStudioProjectFile(t, projectsDir, "Beta", "box", user2)

	if err := backfillStudioProjectRegistry(projectsDir); err != nil {
		t.Fatalf("backfillStudioProjectRegistry: %v", err)
	}

	// Verify GET /projects serves exclusively from registry (even if .clst file is temporarily removed).
	if err := os.Remove(alphaPath); err != nil {
		t.Fatal(err)
	}

	req := withStudioUser(httptest.NewRequest(http.MethodGet, "/projects", nil), UserInfo{
		Id:    user1.Id,
		Email: user1.Email,
	})
	rr := httptest.NewRecorder()
	GetProjectsHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GetProjectsHandler status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var listed []repository.ProjectInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode projects: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != "Alpha" || listed[0].Icon != "film" {
		t.Fatalf("unexpected projects for user1: %+v", listed)
	}

	// Re-running backfill prunes deleted Alpha and keeps Beta.
	if err := backfillStudioProjectRegistry(projectsDir); err != nil {
		t.Fatalf("backfillStudioProjectRegistry (prune): %v", err)
	}
	u1Projects, err := listStudioProjectsForUser(user1.Id)
	if err != nil {
		t.Fatalf("listStudioProjectsForUser(user1): %v", err)
	}
	if len(u1Projects) != 0 {
		t.Fatalf("expected Alpha to be pruned, got %+v", u1Projects)
	}

	// Rename Beta -> Gamma and verify registry tracks the new name.
	gammaPath := filepath.Join(projectsDir, "Gamma.clst")
	if err := os.Rename(betaPath, gammaPath); err != nil {
		t.Fatal(err)
	}
	if err := renameStudioProjectInIndex("Beta", "Gamma", gammaPath); err != nil {
		t.Fatalf("renameStudioProjectInIndex: %v", err)
	}
	u2Projects, err := listStudioProjectsForUser(user2.Id)
	if err != nil {
		t.Fatalf("listStudioProjectsForUser(user2): %v", err)
	}
	if len(u2Projects) != 1 || u2Projects[0].Name != "Gamma" {
		t.Fatalf("expected Gamma after rename, got %+v", u2Projects)
	}

	if err := deleteStudioProjectFromIndex("Gamma"); err != nil {
		t.Fatalf("deleteStudioProjectFromIndex: %v", err)
	}
	u2Projects, err = listStudioProjectsForUser(user2.Id)
	if err != nil {
		t.Fatalf("listStudioProjectsForUser(user2 after delete): %v", err)
	}
	if len(u2Projects) != 0 {
		t.Fatalf("expected 0 projects after delete, got %+v", u2Projects)
	}
}
