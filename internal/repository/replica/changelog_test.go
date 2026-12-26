package replica

import (
	"context"
	"testing"

	"clustta/internal/repository"
	"clustta/internal/repository/migrations"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/utils"

	"github.com/jmoiron/sqlx"
)

func setupChangelogProject(t *testing.T) *sqlx.DB {
	t.Helper()
	db := openTestProject(t)
	db.MustExec(`UPDATE role SET view_template = 1, create_asset = 1, manage_integrations = 1 WHERE id = 'role-admin'`)
	db.MustExec(`INSERT INTO collection_type(id, mtime, name, icon) VALUES ('ct-1', 1, 'Shot', 'folder')`)
	db.MustExec(`INSERT INTO asset_type(id, mtime, name, icon) VALUES ('at-1', 1, 'Model', 'box')`)
	db.MustExec(`INSERT INTO collection(id, mtime, created_at, name, parent_id, collection_type_id, is_shared, trashed) VALUES ('col-1', 1, '2026-01-01', 'Shots', '', 'ct-1', 1, 0)`)
	db.MustExec(`INSERT INTO status(id, mtime, name, short_name, color) VALUES ('st-done', 1, 'Done', 'DN', '#00ff00')`)
	tx := db.MustBegin()
	if err := migrations.EnsureChangelogSchema(tx); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestChangelogRollbackAndCoalescing(t *testing.T) {
	db := setupChangelogProject(t)
	ctx := context.Background()

	tx := db.MustBegin()
	initResp, err := Changes(ctx, tx, "proj-1", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if initResp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT || initResp.Cursor == "" {
		t.Fatalf("expected snapshot with cursor, got mode=%v cursor=%q", initResp.Mode, initResp.Cursor)
	}
	if initResp.EffectiveRole == nil || initResp.EffectiveRole.Id != "role-admin" {
		t.Fatalf("expected snapshot effective role role-admin, got %+v", initResp.EffectiveRole)
	}
	cursor := initResp.Cursor

	// Rolled-back write produces no changelog entries.
	tx = db.MustBegin()
	tx.MustExec(`INSERT INTO tag(id, mtime, name) VALUES ('tg-rb', 10, 'rollback')`)
	tx.Rollback()

	tx = db.MustBegin()
	upToDateResp, err := Changes(ctx, tx, "proj-1", "admin", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if upToDateResp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_UP_TO_DATE {
		t.Fatalf("expected UP_TO_DATE after rollback, got %v", upToDateResp.Mode)
	}

	// Multiple edits to the same tag coalesce to one row; deleted status produces a tomb.
	tx = db.MustBegin()
	tx.MustExec(`UPDATE tag SET name = 'v1', mtime = 101 WHERE id = 'tg-1'`)
	tx.MustExec(`UPDATE tag SET name = 'v2', mtime = 102 WHERE id = 'tg-1'`)
	tx.MustExec(`DELETE FROM status WHERE id = 'st-1'`)
	tx.MustExec(`INSERT OR REPLACE INTO config(name, value, mtime) VALUES ('project_icon', 'icon-v2', 103)`)
	tx.Commit()

	tx = db.MustBegin()
	incResp, err := Changes(ctx, tx, "proj-1", "admin", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if incResp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_INCREMENTAL {
		t.Fatalf("expected INCREMENTAL, got %v", incResp.Mode)
	}
	if len(incResp.Data.Tags) != 1 || incResp.Data.Tags[0].Name != "v2" {
		t.Fatalf("expected coalesced tag v2, got %+v", incResp.Data.Tags)
	}
	if len(incResp.Deletions) != 1 || incResp.Deletions[0].TableName != "status" || incResp.Deletions[0].Id != "st-1" {
		t.Fatalf("expected deletion for st-1, got %+v", incResp.Deletions)
	}
	if len(incResp.Settings) != 1 || incResp.Settings[0].Key != "project_icon" || string(incResp.Settings[0].Value) != "icon-v2" {
		t.Fatalf("expected project_icon setting update, got %+v", incResp.Settings)
	}
	if incResp.EffectiveRole != nil {
		t.Fatalf("expected unchanged role omitted in incremental response, got %+v", incResp.EffectiveRole)
	}
}

func TestChangelogVisibilityRemovalsAndFallbacks(t *testing.T) {
	db := setupChangelogProject(t)
	ctx := context.Background()

	db.MustExec(`INSERT INTO asset(id, mtime, created_at, name, extension, collection_id, asset_type_id, status_id, assignee_id, trashed) VALUES ('a-1', 10, '2026-01-01', 'Hero', '.blend', 'col-1', 'at-1', 'st-1', 'artist', 0)`)

	tx := db.MustBegin()
	initResp, err := Changes(ctx, tx, "proj-1", "artist", "")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	cursor := initResp.Cursor

	// Moving asset to done hides it from artist -> falls back to SNAPSHOT with no hidden ID leaked in Deletions.
	db.MustExec(`UPDATE asset SET status_id = 'st-done', mtime = 20 WHERE id = 'a-1'`)

	tx = db.MustBegin()
	resp, err := Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on asset status change for restricted role, got %v", resp.Mode)
	}
	if len(resp.Deletions) != 0 {
		t.Fatalf("did not expect hidden IDs leaked in deletions, got %+v", resp.Deletions)
	}
	cursor = resp.Cursor

	// Safe unrestricted scope (tag) stays INCREMENTAL for restricted artist.
	db.MustExec(`UPDATE tag SET name = 'artist-safe', mtime = 25 WHERE id = 'tg-1'`)
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_INCREMENTAL {
		t.Fatalf("expected INCREMENTAL for safe tag scope, got %v", resp.Mode)
	}
	if len(resp.Data.Tags) != 1 || resp.Data.Tags[0].Name != "artist-safe" {
		t.Fatalf("expected tag artist-safe, got %+v", resp.Data.Tags)
	}
	cursor = resp.Cursor

	// Transitive visibility change (collection_assignee) forces SNAPSHOT for non-full-visibility artist.
	db.MustExec(`INSERT INTO collection_assignee(id, mtime, collection_id, assignee_id) VALUES ('ca-1', 30, 'col-1', 'artist')`)
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on collection_assignee change, got %v", resp.Mode)
	}
	cursor = resp.Cursor

	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", "not-a-valid-cursor")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on malformed cursor, got %v", resp.Mode)
	}

	db.MustExec(`UPDATE role SET view_done_asset = 1, mtime = 40 WHERE id = 'role-artist'`)
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on role change, got %v", resp.Mode)
	}
	cursor = resp.Cursor

	// Generation reset via ResetChangelogGeneration forces SNAPSHOT.
	tx = db.MustBegin()
	if err := migrations.ResetChangelogGeneration(tx); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on generation reset, got %v", resp.Mode)
	}
	cursor = resp.Cursor

	// Decreasing mtime on an entity then deletion with cleared tomb emits the final seq mtime.
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	adminCur := resp.Cursor
	tx.Commit()
	db.MustExec(`INSERT INTO tag(id, mtime, name) VALUES ('tg-dec', 900, 'dec')`)
	db.MustExec(`UPDATE tag SET mtime = 111 WHERE id = 'tg-dec'`)
	db.MustExec(`DELETE FROM tag WHERE id = 'tg-dec'`)
	db.MustExec(`DELETE FROM tomb WHERE table_name = 'tag' AND id = 'tg-dec'`)
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "admin", adminCur)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_INCREMENTAL || len(resp.Deletions) != 1 || resp.Deletions[0].Mtime != 111 {
		t.Fatalf("expected deletion mtime 111 from latest seq, got mode=%v deletions=%+v", resp.Mode, resp.Deletions)
	}

	// Pruned cursor falls back to SNAPSHOT.
	for i := 0; i < 5; i++ {
		db.MustExec(`INSERT OR REPLACE INTO tag(id, mtime, name) VALUES ('tg-p', ?, 'p')`, 100+i)
	}
	tx = db.MustBegin()
	if err := utils.PruneProjectChangelog(tx, 2); err != nil {
		t.Fatal(err)
	}
	tx.Commit()

	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "artist", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on pruned cursor, got %v", resp.Mode)
	}
}

func TestChangelogUnlinkedIntegrationMappingFallsBackToSnapshot(t *testing.T) {
	db := setupChangelogProject(t)
	ctx := context.Background()

	db.MustExec(`INSERT INTO asset(id, mtime, created_at, name, extension, collection_id, asset_type_id, status_id, assignee_id, trashed) VALUES ('a-int', 10, '2026-01-01', 'Hero', '.blend', 'col-1', 'at-1', 'st-1', 'admin', 0)`)
	db.MustExec(`INSERT INTO integration_project(id, mtime, integration_id, external_project_id) VALUES ('ip-1', 10, 'int-1', 'ext-p1')`)
	db.MustExec(`INSERT INTO integration_asset_mapping(id, mtime, integration_id, external_id, external_name, asset_id) VALUES ('iam-1', 10, 'int-1', 'ext-1', 'HeroTask', 'a-int')`)

	tx := db.MustBegin()
	initResp, err := Changes(ctx, tx, "proj-1", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	cursor := initResp.Cursor

	// Unlinking via UpdateAssetMapping keeps the row live but hides it from the filtered query.
	tx = db.MustBegin()
	if _, err := repository.UpdateAssetMapping(tx, "iam-1", "HeroTask", "", "", "", "[]", "{}", "", "", "2026-01-02T00:00:00Z"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx = db.MustBegin()
	resp, err := Changes(ctx, tx, "proj-1", "admin", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()

	var count int
	if err := db.Get(&count, "SELECT COUNT(*) FROM integration_asset_mapping WHERE id = 'iam-1'"); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected unlinked mapping row to remain live")
	}
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT {
		t.Fatalf("expected SNAPSHOT fallback on unlinked live mapping, got %v", resp.Mode)
	}
	for _, d := range resp.Deletions {
		if d.TableName == "integration_asset_mapping" && d.Id == "iam-1" {
			t.Fatalf("unexpected deletion tomb for live unlinked mapping: %+v", d)
		}
	}

	// Deleting a visible mapping emits an incremental deletion to admin.
	db.MustExec(`INSERT INTO integration_asset_mapping(id, mtime, integration_id, external_id, external_name, asset_id) VALUES ('iam-2', 20, 'int-1', 'ext-2', 'PropTask', 'a-int')`)
	tx = db.MustBegin()
	initResp, err = Changes(ctx, tx, "proj-1", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	cursor = initResp.Cursor

	db.MustExec(`DELETE FROM integration_asset_mapping WHERE id = 'iam-2'`)
	tx = db.MustBegin()
	resp, err = Changes(ctx, tx, "proj-1", "admin", cursor)
	if err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if resp.Mode != pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_INCREMENTAL {
		t.Fatalf("expected INCREMENTAL for deleted mapping, got %v", resp.Mode)
	}
	if len(resp.Deletions) != 1 || resp.Deletions[0].TableName != "integration_asset_mapping" || resp.Deletions[0].Id != "iam-2" {
		t.Fatalf("expected deletion for iam-2, got %+v", resp.Deletions)
	}
}

func TestSnapshotIgnoresStaleUserTombAndSchemaCleansItUp(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()

	// Seed a stale user tomb that contradicts the live 'artist' row.
	db.MustExec(`INSERT INTO tomb(id, mtime, table_name, synced) VALUES ('artist', 50, 'user', 0)`)

	// Snapshot must succeed and omit the stale tomb instead of failing with ErrInvalidSnapshot.
	tx := db.MustBegin()
	resp, err := Changes(ctx, tx, "proj-1", "admin", "")
	if err != nil {
		tx.Rollback()
		t.Fatalf("expected Snapshot to ignore stale user tomb, got error: %v", err)
	}
	tx.Commit()
	for _, d := range resp.Deletions {
		if d.TableName == "user" && d.Id == "artist" {
			t.Fatalf("expected stale user tomb omitted from snapshot deletions, got %+v", d)
		}
	}

	// EnsureChangelogSchema removes existing contradictory tombs and installs user_insert_clear_tomb.
	tx = db.MustBegin()
	if err := migrations.EnsureChangelogSchema(tx); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var tombCount int
	if err := db.Get(&tombCount, "SELECT COUNT(*) FROM tomb WHERE id = 'artist' AND lower(table_name) = 'user'"); err != nil {
		t.Fatal(err)
	}
	if tombCount != 0 {
		t.Fatalf("expected EnsureChangelogSchema to remove stale user tomb, got %d", tombCount)
	}

	// Deleting and re-inserting a user automatically clears its tomb via trigger.
	db.MustExec(`DELETE FROM user WHERE id = 'artist'`)
	if err := db.Get(&tombCount, "SELECT COUNT(*) FROM tomb WHERE id = 'artist' AND lower(table_name) = 'user'"); err != nil {
		t.Fatal(err)
	}
	if tombCount != 1 {
		t.Fatalf("expected delete trigger to insert user tomb, got %d", tombCount)
	}
	db.MustExec(`INSERT INTO user(id, mtime, added_at, first_name, last_name, username, email, role_id) VALUES ('artist', 2, '2026-01-02', 'Ar', 'Tist', 'artist', 'artist@example.com', 'role-artist')`)
	if err := db.Get(&tombCount, "SELECT COUNT(*) FROM tomb WHERE id = 'artist' AND lower(table_name) = 'user'"); err != nil {
		t.Fatal(err)
	}
	if tombCount != 0 {
		t.Fatalf("expected user_insert_clear_tomb trigger to clear tomb on re-insert, got %d", tombCount)
	}
}
