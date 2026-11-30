package sync_service

import (
	"path/filepath"
	"testing"

	"clustta/internal/repository"
	"clustta/internal/repository/models"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestCheckpointTagAssignmentRequiresManageDependencies(t *testing.T) {
	db, err := sqlx.Open("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(repository.ProjectSchema); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO role (id, mtime, name) VALUES ('artist-role', 1, 'artist');
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Studio', 'Artist', 'artist', 'artist@example.com', 'artist-role');
	`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	data := ProjectData{AssetCheckpointTags: []models.AssetCheckpointTag{{Id: "assignment"}}}
	err = AuthorizeProjectDataWrite(tx, "artist", false, data)
	if err == nil {
		t.Fatal("expected checkpoint tag permission error")
	}

	if _, err = tx.Exec("UPDATE role SET manage_dependencies = 1 WHERE id = 'artist-role'"); err != nil {
		t.Fatal(err)
	}
	if err = AuthorizeProjectDataWrite(tx, "artist", false, data); err != nil {
		t.Fatalf("expected manage_dependencies to allow checkpoint tag assignment: %v", err)
	}
}

func TestCheckpointMetadataUpdateRequiresCreateCheckpoint(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name) VALUES ('artist-role', 1, 'artist');
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Studio', 'Artist', 'artist', 'artist@example.com', 'artist-role');
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, assignee_id)
		VALUES ('output', 1, 1, 'Output', '.fbx', 'status', 'type', 'artist');
		INSERT INTO asset_checkpoint
			(id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id)
		VALUES ('output-v1', 1, 1, 'output', 'hash', 1, 1, '', 'artist');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()
	data := ProjectData{AssetsCheckpoints: []models.Checkpoint{{Id: "output-v1", MTime: 2}}}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err == nil {
		t.Fatal("expected checkpoint update permission error")
	}
	if _, err := tx.Exec("UPDATE role SET create_checkpoint = 1 WHERE id = 'artist-role'"); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err != nil {
		t.Fatalf("expected create_checkpoint to allow metadata update: %v", err)
	}
}

func TestCheckpointPreviewCanUpdateAssetThumbnail(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, create_checkpoint) VALUES ('artist-role', 1, 'artist', 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Studio', 'Artist', 'artist', 'artist@example.com', 'artist-role');
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, assignee_id)
		VALUES ('asset', 1, 1, 'Asset', '.blend', 'status', 'type', 'artist');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()

	data := ProjectData{
		Assets: []models.Asset{{
			Id: "asset", MTime: 2, Name: "Asset", Extension: ".blend",
			StatusId: "status", AssetTypeId: "type", PreviewId: "preview", AssigneeId: "artist",
		}},
		AssetsCheckpoints: []models.Checkpoint{{
			Id: "checkpoint", MTime: 2, AssetId: "asset", PreviewId: "preview",
		}},
	}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err != nil {
		t.Fatalf("expected checkpoint preview to allow thumbnail update: %v", err)
	}
}

func TestCheckpointPushCanUpdateIntegrationBookkeeping(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, create_checkpoint) VALUES ('artist-role', 1, 'artist', 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Studio', 'Artist', 'artist', 'artist@example.com', 'artist-role');
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, assignee_id)
		VALUES ('asset', 1, 1, 'Asset', '.blend', 'status', 'type', 'artist');
		INSERT INTO integration_asset_mapping
			(id, mtime, integration_id, external_id, external_name, asset_id)
		VALUES ('mapping', 1, 'kitsu', 'external', 'Asset', 'asset');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()

	checkpoint := models.Checkpoint{Id: "checkpoint", MTime: 2, AssetId: "asset"}
	mapping := models.IntegrationAssetMapping{
		Id: "mapping", MTime: 2, IntegrationId: "kitsu", ExternalId: "external",
		ExternalName: "Asset", AssetId: "asset", LastPushedCheckpointId: "checkpoint",
		ExternalAssignees: "[]", ExternalMetadata: "{}", SyncedAt: "2026-10-01T00:00:00Z",
	}
	data := ProjectData{
		AssetsCheckpoints:        []models.Checkpoint{checkpoint},
		IntegrationAssetMappings: []models.IntegrationAssetMapping{mapping},
	}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err != nil {
		t.Fatalf("expected checkpoint push bookkeeping to be allowed: %v", err)
	}

	mapping.ExternalName = "Changed"
	data.IntegrationAssetMappings = []models.IntegrationAssetMapping{mapping}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err == nil {
		t.Fatal("expected integration metadata change to require manage_integrations")
	}
}

func TestProjectWideScopeAllowsRootAssetCreation(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, create_asset, project_wide_scope)
		VALUES ('scoped-role', 1, 'scoped', 1, 0), ('manager-role', 1, 'production manager', 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES
			('scoped', 1, 1, 'Scoped', 'User', 'scoped', 'scoped@example.com', 'scoped-role'),
			('manager', 1, 1, 'Production', 'Manager', 'manager', 'manager@example.com', 'manager-role');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()
	data := ProjectData{Assets: []models.Asset{{Id: "new-asset"}}}

	if err := AuthorizeProjectDataWrite(tx, "scoped", false, data); err == nil {
		t.Fatal("expected root creation to require project-wide scope")
	}
	if err := AuthorizeProjectDataWrite(tx, "manager", false, data); err != nil {
		t.Fatalf("expected project-wide role to create at root: %v", err)
	}
}

func TestProjectWideScopeAllowsAssetAndCheckpointCreationTogether(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, create_asset, create_checkpoint, project_wide_scope)
		VALUES ('manager-role', 1, 'production manager', 1, 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('manager', 1, 1, 'Production', 'Manager', 'manager', 'manager@example.com', 'manager-role');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()
	data := ProjectData{
		Assets: []models.Asset{{Id: "new-asset"}},
		AssetsCheckpoints: []models.Checkpoint{{
			Id: "new-checkpoint", AssetId: "new-asset",
		}},
	}

	if err := AuthorizeProjectDataWrite(tx, "manager", false, data); err != nil {
		t.Fatalf("expected same-payload asset and checkpoint creation: %v", err)
	}
}

func TestScopedRoleUsesAuthorizedIncomingCollections(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (
			id, mtime, name, create_collection, create_asset, update_asset,
			create_checkpoint, assign_asset
		) VALUES ('artist-role', 1, 'artist', 1, 1, 1, 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Scoped', 'Artist', 'artist', 'artist@example.com', 'artist-role');
		INSERT INTO collection (
			id, created_at, mtime, name, description, collection_type_id, parent_id
		) VALUES ('assigned', 1, 1, 'Assigned', '', 'collection-type', '');
		INSERT INTO collection_assignee (id, mtime, collection_id, assignee_id)
		VALUES ('assignment', 1, 'assigned', 'artist');
		INSERT INTO asset (
			id, created_at, mtime, name, extension, status_id, asset_type_id, collection_id
		) VALUES ('existing-asset', 1, 1, 'Existing', 'blend', 'status', 'asset-type', 'assigned');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()
	data := ProjectData{
		Collections: []models.Collection{
			{Id: "new-grandchild", ParentId: "new-child"},
			{Id: "new-child", ParentId: "assigned"},
		},
		CollectionAssignees: []models.CollectionAssignee{{
			Id: "new-assignment", CollectionId: "new-grandchild", AssigneeId: "other",
		}},
		Assets: []models.Asset{
			{Id: "new-asset", CollectionId: "new-grandchild"},
			{
				Id: "existing-asset", MTime: 2, Name: "Existing", Extension: "blend",
				StatusId: "status", AssetTypeId: "asset-type", CollectionId: "new-grandchild",
			},
		},
		AssetsCheckpoints: []models.Checkpoint{{
			Id: "new-checkpoint", AssetId: "new-asset",
		}},
	}

	if err := AuthorizeProjectDataWrite(tx, "artist", false, data); err != nil {
		t.Fatalf("expected authorized incoming hierarchy to remain in scope: %v", err)
	}

	outOfScope := ProjectData{
		Collections: []models.Collection{{Id: "outside-root"}},
	}
	if err := AuthorizeProjectDataWrite(tx, "artist", false, outOfScope); err == nil {
		t.Fatal("expected root collection creation to remain outside scoped role access")
	}
}

func TestPermanentAssetDeletionRequiresPurgeTrash(t *testing.T) {
	role := models.Role{DeleteAsset: true, ProjectWideScope: true}
	tomb := repository.Tomb{Id: "asset", TableName: "asset"}
	if err := authorizeTomb(role, true, true, tomb); err == nil {
		t.Fatal("expected permanent deletion to require purge_trash")
	}
	role.PurgeTrash = true
	if err := authorizeTomb(role, true, true, tomb); err != nil {
		t.Fatalf("expected purge_trash to allow permanent deletion: %v", err)
	}
}

func TestLegacyPermanentAssetDeletionUsesDeletePermission(t *testing.T) {
	role := models.Role{DeleteAsset: true}
	tomb := repository.Tomb{Id: "asset", TableName: "asset"}
	if err := authorizeTomb(role, false, false, tomb); err != nil {
		t.Fatalf("expected legacy deletion without purge_trash: %v", err)
	}
}

func TestSoftDeleteDoesNotRequireUpdatePermission(t *testing.T) {
	db := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	defer db.Close()
	db.MustExec(repository.ProjectSchema)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, delete_asset, project_wide_scope)
		VALUES ('role', 1, 'deleter', 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('user', 1, 1, 'Delete', 'User', 'deleter', 'deleter@example.com', 'role');
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id)
		VALUES ('asset', 1, 1, 'Asset', '.blend', 'status', 'type');
	`)
	tx := db.MustBegin()
	defer tx.Rollback()
	data := ProjectData{Assets: []models.Asset{{
		Id: "asset", MTime: 2, Name: "Asset", Extension: ".blend",
		StatusId: "status", AssetTypeId: "type", Trashed: true,
	}}}
	if err := AuthorizeProjectDataWrite(tx, "user", false, data); err != nil {
		t.Fatalf("expected delete permission to authorize soft delete: %v", err)
	}
}
