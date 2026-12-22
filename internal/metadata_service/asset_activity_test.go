package metadata_service

import (
	"clustta/internal/projectactivity"
	"clustta/internal/repository"
	"clustta/internal/repository/models"
	pb "clustta/internal/repository/repositorypb"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func openAssetActivityTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Open("sqlite3", filepath.Join(t.TempDir(), "project.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(repository.ProjectSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO role (id, mtime, name, change_status, assign_asset, unassign_asset, update_asset) VALUES ('role', 1, 'Artist', 1, 1, 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id) VALUES
			('actor', 1, '2026-01-01', 'Folu', 'Taiwo', 'folu', 'folu@example.com', 'role'),
			('sarah', 1, '2026-01-01', 'Sarah', 'Johnson', 'sarah', 'sarah@example.com', 'role');
		INSERT INTO status (id, mtime, name, short_name) VALUES ('wip', 1, 'In Progress', 'WIP'), ('approved', 1, 'Approved', 'APR');
		INSERT INTO asset_type (id, mtime, name, icon) VALUES ('generic', 1, 'Generic', 'file'), ('shot', 1, 'Shot', 'camera');
		INSERT INTO collection (id, created_at, mtime, name, collection_type_id, parent_id) VALUES
			('characters', '2026-01-01', 1, 'Characters', 'type', ''), ('shots', '2026-01-01', 1, 'Shots', 'type', '');
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, collection_id, is_resource)
		VALUES ('animation', '2026-01-01', 1, 'Animation', '.blend', 'wip', 'generic', 'characters', 1);
	`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestAssetPatchActivityReportsActualChanges(t *testing.T) {
	db := openAssetActivityTestDB(t)
	tx := db.MustBegin()
	defer tx.Rollback()
	status, assignee, assetType := "approved", "sarah", "shot"
	request := AssetRequest{Assets: []AssetPatch{{Id: "animation", StatusId: &status, AssigneeId: &assignee, AssetTypeId: &assetType}}}
	before := CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	events := mustActivityEvents(t, before, tx)
	want := []AssetActivityEvent{{
		AssetID: "animation", AssetName: "Animation", Kind: AssetUpdatedEvent, AssigneeIDs: []string{"sarah"},
		Summary:        "changed the status of Animation to [APR] and assigned Animation to Sarah Johnson and changed asset type of Animation from Generic to Shot and changed Animation from resource to task",
		AssignedUserID: "sarah", AssigneeID: "sarah", PreviousStatusID: "wip", StatusID: "approved", AssignedSummary: "changed the status of Animation to [APR] and assigned Animation to you and changed asset type of Animation from Generic to Shot and changed Animation from resource to task",
	}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}

	before = CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	if events := mustActivityEvents(t, before, tx); len(events) != 0 {
		t.Fatalf("no-op emitted events: %+v", events)
	}

	unassigned := ""
	request = AssetRequest{Assets: []AssetPatch{{Id: "animation", AssigneeId: &unassigned}}}
	before = CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	events = mustActivityEvents(t, before, tx)
	if len(events) != 1 || events[0].Summary != "removed Sarah Johnson as assignee of Animation" || len(events[0].AssigneeIDs) != 0 {
		t.Fatalf("unassignment events = %+v", events)
	}

	status = "wip"
	request = AssetRequest{Assets: []AssetPatch{{Id: "animation", StatusId: &status}}}
	before = CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	if events := mustActivityEvents(t, before, tx); len(events) != 1 || events[0].Kind != StatusChangedEvent || events[0].Summary != "changed the status of Animation to [WIP]" {
		t.Fatalf("status events: %+v", events)
	}
}

func TestSyncActivityUsesPersistedChangesAndNewCheckpoints(t *testing.T) {
	db := openAssetActivityTestDB(t)
	tx := db.MustBegin()
	defer tx.Rollback()
	assets := []models.Asset{{Id: "animation"}, {Id: "new"}}
	checkpoints := []models.Checkpoint{{Id: "checkpoint"}, {Id: "ignored"}}
	before := CaptureSyncActivity(tx, assets, checkpoints, nil)
	if _, err := tx.Exec(`
		UPDATE asset SET name = 'Final Animation', collection_id = 'shots' WHERE id = 'animation';
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, collection_id)
		VALUES ('new', '2026-01-01', 1, 'Background', '.blend', 'wip', 'generic', 'shots');
		INSERT INTO asset_checkpoint (id, asset_id, created_at, mtime, xxhash_checksum, time_modified, file_size, chunks, author_id, version_number)
		VALUES ('checkpoint', 'animation', '2026-01-01', 1, '', 1, 0, '', 'actor', 3);
	`); err != nil {
		t.Fatal(err)
	}
	events := mustActivityEvents(t, before, tx)
	if len(events) != 3 || events[0].Kind != CheckpointCreatedEvent || events[0].CheckpointID != "checkpoint" ||
		events[0].Summary != "created checkpoint v3 for Final Animation" ||
		events[1].Summary != "renamed Animation to Final Animation and moved Final Animation from Characters to Shots" ||
		events[2].Summary != "created Background in Shots" {
		t.Fatalf("unexpected sync events: %+v", events)
	}

	before = CaptureSyncActivity(tx, assets, checkpoints, nil)
	if events := mustActivityEvents(t, before, tx); len(events) != 0 {
		t.Fatalf("repeated sync emitted events: %+v", events)
	}
	before = CaptureSyncActivity(tx, assets, nil, nil)
	if _, err := tx.Exec(`UPDATE asset SET trashed = 1 WHERE id = 'animation'`); err != nil {
		t.Fatal(err)
	}
	if events := mustActivityEvents(t, before, tx); len(events) != 1 || events[0].Summary != "moved Final Animation to trash" {
		t.Fatalf("trash events: %+v", events)
	}
	before = CaptureSyncActivity(tx, assets, nil, nil)
	if _, err := tx.Exec(`UPDATE asset SET trashed = 0 WHERE id = 'animation'`); err != nil {
		t.Fatal(err)
	}
	if events := mustActivityEvents(t, before, tx); len(events) != 1 || events[0].Summary != "restored Final Animation" {
		t.Fatalf("restore events: %+v", events)
	}
}

func TestCapturePublishActivityUncappedCheckpointsAndReplay(t *testing.T) {
	db := openAssetActivityTestDB(t)
	tx := db.MustBegin()
	defer tx.Rollback()

	checkpoints := make([]*pb.Checkpoint, 0, 7)
	for i := 1; i <= 7; i++ {
		checkpoints = append(checkpoints, &pb.Checkpoint{Id: fmt.Sprintf("cp-%d", i)})
	}
	rows := &pb.ProjectData{
		Assets:            []*pb.Asset{{Id: "new-asset"}, {Id: "animation"}},
		AssetsCheckpoints: checkpoints,
	}
	before := CapturePublishActivity(tx, rows, []*pb.Tomb{{TableName: "asset", Id: "gone"}})
	for i := 1; i <= 7; i++ {
		tx.MustExec(`INSERT INTO asset_checkpoint (id, asset_id, created_at, mtime, xxhash_checksum, time_modified, file_size, chunks, author_id, version_number)
			VALUES (?, 'animation', '2026-01-01', 1, '', 1, 0, '', 'actor', ?)`, fmt.Sprintf("cp-%d", i), i)
	}
	tx.MustExec(`INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id, collection_id)
		VALUES ('new-asset', '2026-01-01', 1, 'Prop', '.blend', 'wip', 'generic', 'shots')`)

	events := mustActivityEvents(t, before, tx)
	cpCount := 0
	for _, ev := range events {
		if ev.Kind == CheckpointCreatedEvent {
			cpCount++
		}
	}
	if cpCount != 7 {
		t.Fatalf("expected all 7 checkpoint events (uncapped), got %d", cpCount)
	}

	replayBefore := CapturePublishActivity(tx, rows, nil)
	if replayEvents := mustActivityEvents(t, replayBefore, tx); len(replayEvents) != 0 {
		t.Fatalf("expected no replay events, got %+v", replayEvents)
	}
}

func TestCaptureAssetIDsAndDispatcher(t *testing.T) {
	db := openAssetActivityTestDB(t)
	tx := db.MustBegin()
	defer tx.Rollback()

	before := CaptureAssetIDs(tx, []string{"animation"})
	tx.MustExec(`UPDATE asset SET status_id = 'approved', assignee_id = 'sarah' WHERE id = 'animation'`)
	events := mustActivityEvents(t, before, tx)
	if len(events) != 1 || events[0].AssignedUserID != "sarah" {
		t.Fatalf("unexpected CaptureAssetIDs events: %+v", events)
	}

	var gotA, gotB int
	unregA := RegisterMutationConsumer(func(m CommittedMutation) {
		gotA += len(m.Events)
	})
	unregB := RegisterMutationConsumer(func(m CommittedMutation) {
		gotB += len(m.Events)
	})
	defer unregB()

	DispatchCommittedMutation(CommittedMutation{Source: MutationSourceIntegration, Events: nil})
	if gotA != 0 || gotB != 0 {
		t.Fatalf("expected empty events to be a no-op")
	}
	DispatchCommittedMutation(CommittedMutation{Source: MutationSourceIntegration, Events: events})
	if gotA != 1 || gotB != 1 {
		t.Fatalf("expected fan-out to both consumers, got A=%d B=%d", gotA, gotB)
	}
	unregA()
	DispatchCommittedMutation(CommittedMutation{Source: MutationSourceIntegration, Events: events})
	if gotA != 1 || gotB != 2 {
		t.Fatalf("expected unregA to stop deliveries, got A=%d B=%d", gotA, gotB)
	}
}

func mustActivityEvents(t *testing.T, snapshot interface {
	Events(*sqlx.Tx) ([]AssetActivityEvent, error)
}, tx *sqlx.Tx) []AssetActivityEvent {
	t.Helper()
	events, err := snapshot.Events(tx)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestRecordActivityWithMutationTransaction(t *testing.T) {
	db := openAssetActivityTestDB(t)
	tx := db.MustBegin()
	status, assignee := "approved", "sarah"
	request := AssetRequest{Assets: []AssetPatch{{Id: "animation", StatusId: &status, AssigneeId: &assignee}}}
	before := CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordActivity(tx, "actor", "", before); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.Get(&count, "SELECT COUNT(*) FROM project_activity"); err != nil || count != 0 {
		t.Fatalf("rollback left history %d: %v", count, err)
	}
	tx = db.MustBegin()
	before = CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordActivity(tx, "actor", "", before); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = db.MustBegin()
	defer tx.Rollback()
	before = CaptureAssetPatchActivity(tx, request)
	if _, err := ApplyAssets(tx, "actor", request); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordActivity(tx, "actor", "", before); err != nil {
		t.Fatal(err)
	}
	page, err := projectactivity.Read(tx, projectactivity.Scope{Admin: true, Subject: "actor", ProjectID: "project"}, projectactivity.Query{})
	if err != nil || len(page.Items) != 1 || page.Items[0].AssigneeID != "sarah" || page.Items[0].StatusID != "approved" {
		t.Fatalf("recorded activity %+v: %v", page, err)
	}
}
