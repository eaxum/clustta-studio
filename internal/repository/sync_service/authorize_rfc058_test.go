package sync_service

import (
	"clustta/internal/compatibility"
	"clustta/internal/repository"
	"clustta/internal/repository/models"
	"clustta/internal/utils"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestAuthorizeProjectDataWriteBlocksSyncUserAddTombAndAdminHierarchy(t *testing.T) {
	projectPath := filepath.Join(t.TempDir(), "test.clst")
	db, err := sqlx.Open("sqlite3", projectPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if err := utils.CreateSchema(db, repository.ProjectSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	tx := db.MustBegin()
	defer tx.Rollback()

	adminRole, err := repository.CreateRole(tx, "admin-role", "admin", models.RoleAttributes{ChangeRole: true, AddUser: true, RemoveUser: true, ProjectWideScope: true, ManageRoles: true})
	if err != nil {
		t.Fatalf("create admin role: %v", err)
	}
	artistRole, err := repository.CreateRole(tx, "artist-role", "artist", models.RoleAttributes{ViewAsset: true})
	if err != nil {
		t.Fatalf("create artist role: %v", err)
	}
	if _, err := repository.AddKnownUser(tx, "owner-1", "owner@test.com", "owner", "Owner", "User", adminRole.Id, nil, false); err != nil {
		t.Fatalf("add owner: %v", err)
	}
	mgrAttrs := models.RoleAttributes{ChangeRole: true, AddUser: true, RemoveUser: true, ProjectWideScope: true}
	mgrRole, err := repository.CreateRole(tx, "mgr-role", "manager", mgrAttrs)
	if err != nil {
		t.Fatalf("create manager role: %v", err)
	}
	if _, err := repository.AddKnownUser(tx, "mgr-1", "mgr@test.com", "mgr", "Mgr", "User", mgrRole.Id, nil, false); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	if _, err := repository.AddKnownUser(tx, "collab-1", "collab@test.com", "collab", "Col", "Lab", artistRole.Id, nil, false); err != nil {
		t.Fatalf("add collab: %v", err)
	}

	if err := AuthorizeProjectDataWriteForAPI(tx, "mgr-1", false, compatibility.CurrentAPIVersion, ProjectData{
		Users: []models.User{{Id: "ghost-1", RoleId: artistRole.Id}},
	}); err == nil {
		t.Fatal("expected user insert over sync to be denied")
	}
	if err := AuthorizeProjectDataWriteForAPI(tx, "mgr-1", false, compatibility.CurrentAPIVersion, ProjectData{
		Tombs: []repository.Tomb{{Id: "collab-1", TableName: "user"}},
	}); err == nil {
		t.Fatal("expected user tomb over sync to be denied")
	}
	if err := AuthorizeProjectDataWriteForAPI(tx, "mgr-1", false, compatibility.CurrentAPIVersion, ProjectData{
		Users: []models.User{{Id: "collab-1", RoleId: adminRole.Id}},
	}); err == nil {
		t.Fatal("expected non-admin promotion to admin to be denied")
	}
}
