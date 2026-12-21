package replica

import (
	"context"
	"errors"
	"testing"

	"clustta/internal/compatibility"
	"clustta/internal/repository"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/utils"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func openTestProject(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(repository.ProjectSchema); err != nil {
		t.Fatal(err)
	}
	db.MustExec(`INSERT INTO config(name, value, mtime) VALUES ('project_id', 'proj-1', 1)`)
	db.MustExec(`INSERT INTO config(name, value, mtime) VALUES ('project_name', 'Demo', 1)`)
	db.MustExec(`INSERT INTO config(name, value, mtime) VALUES ('sync_token', 'tok-1', 1)`)
	db.MustExec(`INSERT INTO role(id, mtime, name, view_asset, view_collection, view_done_asset, view_checkpoint, manage_statuses, manage_tags, manage_project_settings, project_wide_scope) VALUES ('role-admin', 1, 'admin', 1, 1, 1, 1, 1, 1, 1, 1)`)
	db.MustExec(`INSERT INTO role(id, mtime, name, view_asset, view_collection) VALUES ('role-artist', 1, 'artist', 0, 0)`)
	db.MustExec(`INSERT INTO user(id, mtime, added_at, first_name, last_name, username, email, role_id) VALUES ('admin', 1, '2026-01-01', 'Ad', 'Min', 'admin', 'admin@example.com', 'role-admin')`)
	db.MustExec(`INSERT INTO user(id, mtime, added_at, first_name, last_name, username, email, role_id) VALUES ('artist', 1, '2026-01-01', 'Ar', 'Tist', 'artist', 'artist@example.com', 'role-artist')`)
	db.MustExec(`INSERT INTO status(id, mtime, name, short_name, color) VALUES ('st-1', 100, 'WIP', 'WIP', '#111111')`)
	db.MustExec(`INSERT INTO tag(id, mtime, name) VALUES ('tg-1', 100, 'hero')`)
	return db
}

func TestPublishAtomicUpdateReplayAndConflicts(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()

	// Stale token rejected.
	tx := db.MustBegin()
	_, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-stale",
		ExpectedSyncToken: "wrong",
	})
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}
	tx.Rollback()

	// Unauthorized setting + status write rejected atomically.
	tx = db.MustBegin()
	_, err = Publish(ctx, tx, "proj-1", "artist", compatibility.CurrentAPIVersion, false, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-unauth",
		ExpectedSyncToken: "tok-1",
		Rows: &pb.ProjectData{
			Statuses: []*pb.Status{{Id: "st-1", Mtime: 5, Name: "Hack", ShortName: "HK", Color: "#000000"}},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	tx.Rollback()

	// Valid publish updates existing status/tag even with older mtime, sets & clears settings.
	removeKey := &pb.ReplicaSetting{Key: "project_script_settings"}
	iconVal := []byte("&#128640")
	req := &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-1",
		ExpectedSyncToken: "tok-1",
		Rows: &pb.ProjectData{
			Statuses: []*pb.Status{{Id: "st-1", Mtime: 50, Name: "Review", ShortName: "REV", Color: "#222222"}},
			Tags:     []*pb.Tag{{Id: "tg-1", Mtime: 50, Name: "final"}},
		},
		Settings: []*pb.ReplicaSetting{
			{Key: "project_icon", Value: iconVal},
			removeKey,
		},
	}
	tx = db.MustBegin()
	receipt, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, req)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if receipt.PreviousSyncToken != "tok-1" || receipt.SyncToken == "" || receipt.SyncToken == "tok-1" {
		t.Fatalf("unexpected tokens: prev=%q next=%q", receipt.PreviousSyncToken, receipt.SyncToken)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var statusName, tagName, icon string
	db.Get(&statusName, "SELECT name FROM status WHERE id = 'st-1'")
	db.Get(&tagName, "SELECT name FROM tag WHERE id = 'tg-1'")
	db.Get(&icon, "SELECT value FROM config WHERE name = 'project_icon'")
	if statusName != "Review" || tagName != "final" || icon != "&#128640" {
		t.Fatalf("unexpected updated values: status=%q tag=%q icon=%q", statusName, tagName, icon)
	}

	// Replaying identical operation_id after token rotation returns stored receipt.
	tx = db.MustBegin()
	replay, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, req)
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if replay.SyncToken != receipt.SyncToken {
		t.Fatalf("replay token mismatch: got %q want %q", replay.SyncToken, receipt.SyncToken)
	}
	tx.Rollback()

	// Reusing operation_id with different intent returns ErrOperationConflict.
	divergent := &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-1",
		ExpectedSyncToken: "tok-1",
		Rows: &pb.ProjectData{
			Tags: []*pb.Tag{{Id: "tg-1", Mtime: 99, Name: "other"}},
		},
	}
	tx = db.MustBegin()
	_, err = Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, divergent)
	if !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("expected ErrOperationConflict, got %v", err)
	}
	tx.Rollback()

	// Snapshot reflects updated revision and canonical values.
	tx = db.MustBegin()
	snap, err := Snapshot(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	token, _ := utils.GetProjectSyncToken(tx)
	if snap.SyncToken != token || snap.SyncToken != receipt.SyncToken {
		t.Fatalf("snapshot token mismatch: %q vs %q", snap.SyncToken, receipt.SyncToken)
	}
	tx.Rollback()
}

func TestPublishHandlesAssetDependencySelectors(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()
	db.MustExec(`INSERT INTO dependency_type(id, mtime, name) VALUES ('dt-1', 1, 'ref')`)
	db.MustExec(`INSERT INTO collection_type(id, mtime, name, icon) VALUES ('ct-1', 1, 'Seq', 'folder')`)
	db.MustExec(`INSERT INTO asset_type(id, mtime, name, icon) VALUES ('at-1', 1, 'Model', 'box')`)
	db.MustExec(`INSERT INTO collection(id, created_at, mtime, name, description, collection_type_id, parent_id) VALUES ('c-1', '2026-01-01', 1, 'Shot01', '', 'ct-1', '')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id) VALUES ('a-1', '2026-01-01', 1, 'Shot', '', '.blend', 'st-1', 'at-1', 'c-1')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id) VALUES ('a-2', '2026-01-01', 1, 'Hero', '', '.blend', 'st-1', 'at-1', 'c-1')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id) VALUES ('a-3', '2026-01-01', 1, 'Prop', '', '.blend', 'st-1', 'at-1', 'c-1')`)
	db.MustExec(`INSERT INTO asset_checkpoint(id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id) VALUES ('cp-1', '2026-01-01', 1, 'a-2', 'x', 1, 1, '', 'admin')`)
	db.MustExec(`INSERT INTO asset_checkpoint_tag(id, mtime, asset_id, tag_id, checkpoint_id) VALUES ('act-1', 1, 'a-2', 'tg-1', 'cp-1')`)

	req := &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-deps",
		ExpectedSyncToken: "tok-1",
		Rows: &pb.ProjectData{
			AssetDependencies: []*pb.AssetDependency{
				{Id: "d-float", Mtime: 2, AssetId: "a-1", DependencyId: "a-2", DependencyTypeId: "dt-1", ResolutionMode: "floating"},
				{Id: "d-pin", Mtime: 2, AssetId: "a-3", DependencyId: "a-2", DependencyTypeId: "dt-1", ResolutionMode: "pinned", CheckpointId: "cp-1"},
				{Id: "d-tag", Mtime: 2, AssetId: "a-1", DependencyId: "a-3", DependencyTypeId: "dt-1", ResolutionMode: "tagged", AssetCheckpointTagId: "act-1"},
			},
		},
	}
	tx := db.MustBegin()
	if _, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, true, req); err != nil {
		t.Fatalf("publish failed on asset_dependency selectors: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var nullCheck bool
	db.Get(&nullCheck, "SELECT checkpoint_id IS NULL AND asset_checkpoint_tag_id IS NULL FROM asset_dependency WHERE id = 'd-float'")
	if !nullCheck {
		t.Fatal("expected floating dependency selector columns to be SQL NULL")
	}
}

func TestPublishRejectsProjectNameSetting(t *testing.T) {
	db := openTestProject(t)
	tx := db.MustBegin()
	defer tx.Rollback()
	_, err := Publish(context.Background(), tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-rename",
		ExpectedSyncToken: "tok-1",
		Settings:          []*pb.ReplicaSetting{{Key: "project_name", Value: []byte("Renamed")}},
	})
	if !errors.Is(err, ErrInvalidPublish) {
		t.Fatalf("expected ErrInvalidPublish for project_name setting, got %v", err)
	}
}

func TestPublishReturnsAuthoritativeDeletionTimestamps(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()
	db.MustExec(`INSERT INTO tag(id, mtime, name) VALUES ('tg-del', 100, 'temp')`)

	const bogusClientMtime = int64(9999999999)
	tx := db.MustBegin()
	receipt, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, false, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-del",
		ExpectedSyncToken: "tok-1",
		Deletions: []*pb.Tomb{
			{TableName: "tag", Id: "tg-del", Mtime: bogusClientMtime},
		},
	})
	if err != nil {
		t.Fatalf("publish deletion failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(receipt.AcceptedDeletions) != 1 {
		t.Fatalf("expected 1 accepted deletion, got %d", len(receipt.AcceptedDeletions))
	}
	var storedMtime int64
	if err := db.Get(&storedMtime, "SELECT mtime FROM tomb WHERE id = 'tg-del' AND table_name = 'tag'"); err != nil {
		t.Fatal(err)
	}
	if receipt.AcceptedDeletions[0].Mtime != storedMtime {
		t.Fatalf("receipt deletion mtime %d != stored tomb mtime %d", receipt.AcceptedDeletions[0].Mtime, storedMtime)
	}
	if receipt.AcceptedDeletions[0].Mtime == bogusClientMtime {
		t.Fatal("receipt echoed client-submitted deletion mtime instead of server tomb mtime")
	}
}

func TestPublishReceiptReplayReauthorizesCaller(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()
	db.MustExec(`INSERT INTO collection_type(id, mtime, name, icon) VALUES ('ct-1', 1, 'Seq', 'folder')`)
	db.MustExec(`INSERT INTO asset_type(id, mtime, name, icon) VALUES ('at-1', 1, 'Model', 'box')`)
	db.MustExec(`INSERT INTO collection(id, created_at, mtime, name, description, collection_type_id, parent_id) VALUES ('c-1', '2026-01-01', 1, 'Shot01', '', 'ct-1', '')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id, assignee_id) VALUES ('a-1', '2026-01-01', 1, 'Hero', '', '.blend', 'st-1', 'at-1', 'c-1', 'artist')`)
	db.MustExec(`UPDATE role SET update_asset = 1 WHERE id = 'role-artist'`)

	req := &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-artist-edit",
		ExpectedSyncToken: "tok-1",
		Rows: &pb.ProjectData{
			Assets: []*pb.Asset{{
				Id:           "a-1",
				CreatedAt:    "2026-01-01",
				Mtime:        5,
				Name:         "HeroUpdated",
				Description:  "",
				Extension:    ".blend",
				StatusId:     "st-1",
				AssetTypeId:  "at-1",
				CollectionId: "c-1",
				AssigneeId:   "artist",
			}},
		},
	}
	tx := db.MustBegin()
	if _, err := Publish(ctx, tx, "proj-1", "artist", compatibility.CurrentAPIVersion, false, req); err != nil {
		t.Fatalf("initial artist publish failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Remove user from project completely -> forbidden on replay.
	db.MustExec(`DELETE FROM user WHERE id = 'artist'`)
	tx = db.MustBegin()
	_, err := Publish(ctx, tx, "proj-1", "artist", compatibility.CurrentAPIVersion, false, req)
	tx.Rollback()
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on removed-user receipt replay, got %v", err)
	}
}

func TestPublishRemoveAndReaddUserCycle(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()

	tx := db.MustBegin()
	r1, err := Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, true, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-rm-user",
		ExpectedSyncToken: "tok-1",
		Deletions:         []*pb.Tomb{{TableName: "user", Id: "artist", Mtime: 10}},
	})
	if err != nil {
		t.Fatalf("remove user publish failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx = db.MustBegin()
	_, err = Publish(ctx, tx, "proj-1", "admin", compatibility.CurrentAPIVersion, true, &pb.ReplicaPublishRequest{
		ContractVersion:   ContractVersion,
		ProjectId:         "proj-1",
		OperationId:       "op-readd-user",
		ExpectedSyncToken: r1.SyncToken,
		Rows: &pb.ProjectData{
			Users: []*pb.User{{
				Id:        "artist",
				Mtime:     20,
				AddedAt:   "2026-01-02",
				FirstName: "Ar",
				LastName:  "Tist",
				Username:  "artist",
				Email:     "artist@example.com",
				RoleId:    "role-artist",
			}},
		},
	})
	if err != nil {
		t.Fatalf("re-add user publish failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var count, tombCount int
	db.Get(&count, "SELECT COUNT(*) FROM user WHERE id = 'artist'")
	db.Get(&tombCount, "SELECT COUNT(*) FROM tomb WHERE id = 'artist' AND table_name = 'user'")
	if count != 1 || tombCount != 0 {
		t.Fatalf("unexpected user/tomb state after re-add: users=%d tombs=%d", count, tombCount)
	}
}

func TestSnapshotIncludesDependencyReferencedCheckpointsAndFiltersPreviews(t *testing.T) {
	db := openTestProject(t)
	ctx := context.Background()
	db.MustExec(`INSERT INTO config(name, value, mtime) VALUES ('project_preview', 'prev-proj', 1)`)
	db.MustExec(`INSERT INTO dependency_type(id, mtime, name) VALUES ('dt-1', 1, 'ref')`)
	db.MustExec(`INSERT INTO collection_type(id, mtime, name, icon) VALUES ('ct-1', 1, 'Seq', 'folder')`)
	db.MustExec(`INSERT INTO asset_type(id, mtime, name, icon) VALUES ('at-1', 1, 'Model', 'box')`)
	db.MustExec(`INSERT INTO collection(id, created_at, mtime, name, description, collection_type_id, parent_id, preview_id) VALUES ('c-1', '2026-01-01', 1, 'Shot01', '', 'ct-1', '', 'prev-col')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id, assignee_id, preview_id) VALUES ('a-vis', '2026-01-01', 1, 'Shot', '', '.blend', 'st-1', 'at-1', 'c-1', 'artist', 'prev-vis')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id, assignee_id, preview_id) VALUES ('a-vis-2', '2026-01-01', 1, 'Shot2', '', '.blend', 'st-1', 'at-1', 'c-1', 'artist', 'prev-vis-2')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id, assignee_id, preview_id) VALUES ('a-dep', '2026-01-01', 1, 'Hero', '', '.blend', 'st-1', 'at-1', 'c-1', 'admin', 'prev-dep')`)
	db.MustExec(`INSERT INTO asset(id, created_at, mtime, name, description, extension, status_id, asset_type_id, collection_id, assignee_id, preview_id) VALUES ('a-hid', '2026-01-01', 1, 'Secret', '', '.blend', 'st-1', 'at-1', 'c-1', 'admin', 'prev-hid')`)
	db.MustExec(`INSERT INTO asset_checkpoint(id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id, preview_id) VALUES ('cp-pin', '2026-01-01', 1, 'a-dep', 'x1', 1, 1, '', 'admin', 'prev-cp-pin')`)
	db.MustExec(`INSERT INTO asset_checkpoint(id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id, preview_id) VALUES ('cp-tag', '2026-01-01', 1, 'a-dep', 'x2', 1, 1, '', 'admin', 'prev-cp-tag')`)
	db.MustExec(`INSERT INTO asset_checkpoint(id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id, preview_id) VALUES ('cp-unreg', '2026-01-01', 1, 'a-dep', 'x3', 1, 1, '', 'admin', 'prev-cp-unreg')`)
	db.MustExec(`INSERT INTO asset_checkpoint_tag(id, mtime, asset_id, tag_id, checkpoint_id) VALUES ('act-1', 1, 'a-dep', 'tg-1', 'cp-tag')`)
	db.MustExec(`INSERT INTO asset_dependency(id, mtime, asset_id, dependency_id, dependency_type_id, resolution_mode, checkpoint_id) VALUES ('d-pin', 1, 'a-vis', 'a-dep', 'dt-1', 'pinned', 'cp-pin')`)
	db.MustExec(`INSERT INTO asset_dependency(id, mtime, asset_id, dependency_id, dependency_type_id, resolution_mode, asset_checkpoint_tag_id) VALUES ('d-tag', 1, 'a-vis-2', 'a-dep', 'dt-1', 'tagged', 'act-1')`)

	tx := db.MustBegin()
	defer tx.Rollback()
	snap, err := Snapshot(ctx, tx, "proj-1", "artist", compatibility.CurrentAPIVersion)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	gotCP := map[string]bool{}
	for _, cp := range snap.CanonicalData.AssetsCheckpoints {
		gotCP[cp.Id] = true
	}
	if !gotCP["cp-pin"] || !gotCP["cp-tag"] || gotCP["cp-unreg"] {
		t.Fatalf("unexpected checkpoints for ViewCheckpoint=false: %v", gotCP)
	}
	if len(snap.CanonicalData.AssetCheckpointTags) != 1 || snap.CanonicalData.AssetCheckpointTags[0].Id != "act-1" {
		t.Fatalf("unexpected checkpoint tags for ViewCheckpoint=false: %v", snap.CanonicalData.AssetCheckpointTags)
	}
}
