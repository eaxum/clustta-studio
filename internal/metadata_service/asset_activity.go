package metadata_service

import (
	"clustta/internal/projectactivity"
	"clustta/internal/repository"
	"clustta/internal/repository/models"
	pb "clustta/internal/repository/repositorypb"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

const (
	AssetUpdatedEvent      = "asset.updated"
	StatusChangedEvent     = "status.changed"
	CheckpointCreatedEvent = "checkpoint.created"
)

type AssetActivityEvent struct {
	AssetID            string
	AssetName          string
	CheckpointID       string
	AssigneeIDs        []string
	Kind               string
	Summary            string
	AssignedUserID     string
	AssignedSummary    string
	PreviousAssigneeID string
	AssigneeID         string
	PreviousStatusID   string
	StatusID           string
}

func (event AssetActivityEvent) SummaryFor(userID string) string {
	if userID != "" && userID == event.AssignedUserID && event.AssignedSummary != "" {
		return event.AssignedSummary
	}
	return event.Summary
}

type assetActivityState struct {
	ID              string `db:"id"`
	Name            string `db:"name"`
	StatusID        string `db:"status_id"`
	StatusName      string `db:"status_name"`
	StatusShortName string `db:"status_short_name"`
	AssigneeID      string `db:"assignee_id"`
	AssigneeName    string `db:"assignee_name"`
	AssetTypeID     string `db:"asset_type_id"`
	AssetTypeName   string `db:"asset_type_name"`
	CollectionID    string `db:"collection_id"`
	CollectionName  string `db:"collection_name"`
	IsResource      bool   `db:"is_resource"`
	Trashed         bool   `db:"trashed"`
	Description     string `db:"description"`
	Extension       string `db:"extension"`
	IsLink          bool   `db:"is_link"`
	Pointer         string `db:"pointer"`
	PreviewID       string `db:"preview_id"`
}

type AssetActivitySnapshot struct {
	ids    []string
	states map[string]assetActivityState
	err    error
}

type SyncActivitySnapshot struct {
	assets        AssetActivitySnapshot
	checkpointIDs []string
	collections   projectactivity.CollectionAssignments
	err           error
}

func readAssetActivity(tx *sqlx.Tx, id string) (assetActivityState, error) {
	var state assetActivityState
	err := tx.Get(&state, `
		SELECT a.id, a.name, a.status_id, COALESCE(s.name, '') AS status_name, COALESCE(s.short_name, '') AS status_short_name,
		       a.assignee_id, COALESCE(NULLIF(TRIM(COALESCE(u.first_name, '') || ' ' || COALESCE(u.last_name, '')), ''), u.username, '') AS assignee_name,
		       a.asset_type_id, COALESCE(t.name, '') AS asset_type_name,
		       a.collection_id, COALESCE(NULLIF(TRIM(c.collection_path, '/'), ''), c.name, '') AS collection_name,
		       a.is_resource, a.trashed, a.description, a.extension, a.is_link, a.pointer, a.preview_id
		FROM asset a
		LEFT JOIN status s ON s.id = a.status_id
		LEFT JOIN "user" u ON u.id = a.assignee_id
		LEFT JOIN asset_type t ON t.id = a.asset_type_id
		LEFT JOIN collection c ON c.id = a.collection_id
		WHERE a.id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return assetActivityState{}, nil
	}
	return state, err
}

func CaptureAssetPatchActivity(tx *sqlx.Tx, req AssetRequest) AssetActivitySnapshot {
	ids := make([]string, 0, len(req.Assets))
	for _, patch := range req.Assets {
		ids = append(ids, patch.Id)
	}
	return captureAssetActivity(tx, ids)
}

// CaptureAssetIDs records pre-mutation asset state for explicit asset IDs.
func CaptureAssetIDs(tx *sqlx.Tx, ids []string) AssetActivitySnapshot {
	return captureAssetActivity(tx, ids)
}

func captureAssetActivity(tx *sqlx.Tx, ids []string) AssetActivitySnapshot {
	snapshot := AssetActivitySnapshot{states: make(map[string]assetActivityState, len(ids))}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, captured := snapshot.states[id]; captured {
			continue
		}
		state, err := readAssetActivity(tx, id)
		if err != nil {
			snapshot.err = err
			return snapshot
		}
		snapshot.ids = append(snapshot.ids, id)
		snapshot.states[id] = state
	}
	return snapshot
}

func CaptureSyncActivity(tx *sqlx.Tx, assets []models.Asset, checkpoints []models.Checkpoint, tombs []repository.Tomb, assignees ...[]models.CollectionAssignee) SyncActivitySnapshot {
	ids := make([]string, 0, len(assets))
	for _, asset := range assets {
		ids = append(ids, asset.Id)
	}
	for _, tomb := range tombs {
		if tomb.TableName == "asset" {
			ids = append(ids, tomb.Id)
		}
	}
	snapshot := SyncActivitySnapshot{assets: captureAssetActivity(tx, ids)}
	collectionIDs := []string{}
	for _, set := range assignees {
		for _, row := range set {
			collectionIDs = append(collectionIDs, row.CollectionId)
		}
	}
	for _, tomb := range tombs {
		if tomb.TableName != "collection_assignee" {
			continue
		}
		var collectionID string
		err := tx.Get(&collectionID, "SELECT collection_id FROM collection_assignee WHERE id=?", tomb.Id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			snapshot.err = err
			return snapshot
		}
		collectionIDs = append(collectionIDs, collectionID)
	}
	snapshot.collections, snapshot.err = projectactivity.CaptureCollections(tx, collectionIDs)
	if snapshot.err != nil {
		return snapshot
	}

	seen := make(map[string]bool)
	for _, checkpoint := range checkpoints {
		if checkpoint.Id == "" || seen[checkpoint.Id] {
			continue
		}
		seen[checkpoint.Id] = true
		var exists bool
		if err := tx.Get(&exists, `SELECT EXISTS(SELECT 1 FROM asset_checkpoint WHERE id = ?)`, checkpoint.Id); err != nil {
			snapshot.err = err
			return snapshot
		}
		if !exists {
			snapshot.checkpointIDs = append(snapshot.checkpointIDs, checkpoint.Id)
		}
	}
	return snapshot
}

// CapturePublishActivity captures pre-mutation state for /sync/publish rows and deletions.
func CapturePublishActivity(tx *sqlx.Tx, rows *pb.ProjectData, deletions []*pb.Tomb) SyncActivitySnapshot {
	var assets []models.Asset
	var checkpoints []models.Checkpoint
	if rows != nil {
		assets = make([]models.Asset, 0, len(rows.Assets))
		for _, a := range rows.Assets {
			if a != nil {
				assets = append(assets, models.Asset{Id: a.Id})
			}
		}
		checkpoints = make([]models.Checkpoint, 0, len(rows.AssetsCheckpoints))
		for _, cp := range rows.AssetsCheckpoints {
			if cp != nil {
				checkpoints = append(checkpoints, models.Checkpoint{Id: cp.Id, Trashed: cp.Trashed})
			}
		}
	}
	tombs := make([]repository.Tomb, 0, len(deletions))
	for _, d := range deletions {
		if d != nil {
			tombs = append(tombs, repository.Tomb{TableName: d.TableName, Id: d.Id})
		}
	}
	var assignees []models.CollectionAssignee
	if rows != nil {
		assignees = repository.FromPbCollectionAssignees(rows.CollectionAssignees)
	}
	return CaptureSyncActivity(tx, assets, checkpoints, tombs, assignees)
}

func (snapshot AssetActivitySnapshot) Events(tx *sqlx.Tx) ([]AssetActivityEvent, error) {
	if snapshot.err != nil {
		return nil, snapshot.err
	}
	var events []AssetActivityEvent
	for _, id := range snapshot.ids {
		before := snapshot.states[id]
		after, err := readAssetActivity(tx, id)
		if err != nil {
			return nil, err
		}
		summary := assetActivitySummary(before, after, false)
		if summary == "" {
			continue
		}
		asset := after
		if after.ID == "" {
			asset = before
		}
		event := AssetActivityEvent{
			AssetID: asset.ID, AssetName: asset.Name, Kind: AssetUpdatedEvent,
			Summary: summary, AssigneeIDs: activityAssignees(after.AssigneeID),
			PreviousAssigneeID: before.AssigneeID, AssigneeID: after.AssigneeID,
			PreviousStatusID: before.StatusID, StatusID: after.StatusID,
		}
		if before.StatusID != after.StatusID && summary == statusActivitySummary(after) {
			event.Kind = StatusChangedEvent
		}
		if after.AssigneeID != "" && before.AssigneeID != after.AssigneeID {
			event.AssignedUserID = after.AssigneeID
			event.AssignedSummary = assetActivitySummary(before, after, true)
		}
		events = append(events, event)
	}
	return events, nil
}

func (snapshot SyncActivitySnapshot) Events(tx *sqlx.Tx) ([]AssetActivityEvent, error) {
	if snapshot.err != nil {
		return nil, snapshot.err
	}
	var events []AssetActivityEvent
	for _, id := range snapshot.checkpointIDs {
		var checkpoint struct {
			AssetID string `db:"asset_id"`
			Version int    `db:"version_number"`
			Trashed bool   `db:"trashed"`
		}
		err := tx.Get(&checkpoint, `SELECT asset_id, version_number, trashed FROM asset_checkpoint WHERE id = ?`, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if checkpoint.Trashed {
			continue
		}
		asset, err := readAssetActivity(tx, checkpoint.AssetID)
		if err != nil {
			return nil, err
		}
		if asset.ID == "" || asset.Trashed {
			continue
		}
		events = append(events, AssetActivityEvent{
			AssetID: asset.ID, AssetName: asset.Name, CheckpointID: id, Kind: CheckpointCreatedEvent,
			Summary:     fmt.Sprintf("created checkpoint v%d for %s", checkpoint.Version, asset.Name),
			AssigneeIDs: activityAssignees(asset.AssigneeID),
		})
	}
	assetEvents, err := snapshot.assets.Events(tx)
	if err != nil {
		return nil, err
	}
	return append(events, assetEvents...), nil
}

func activityAssignees(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}

func activityLabel(name, fallback string) string {
	if name != "" {
		return name
	}
	return fallback
}

func collectionActivityLabel(asset assetActivityState) string {
	if asset.CollectionID == "" {
		return "project root"
	}
	return activityLabel(asset.CollectionName, "unknown collection")
}

func assetActivitySummary(before, after assetActivityState, forAssignee bool) string {
	if after.ID == "" {
		if before.ID == "" {
			return ""
		}
		return fmt.Sprintf("deleted %s", before.Name)
	}
	if before.ID == "" {
		if after.Trashed {
			return ""
		}
		summary := fmt.Sprintf("created %s in %s", after.Name, collectionActivityLabel(after))
		if after.AssigneeID != "" {
			summary += " and " + assignmentActivitySummary(before, after, forAssignee)
		}
		return summary
	}

	name := after.Name
	var changes []string
	if before.Name != after.Name {
		changes = append(changes, fmt.Sprintf("renamed %s to %s", before.Name, name))
	}
	if before.CollectionID != after.CollectionID {
		changes = append(changes, fmt.Sprintf("moved %s from %s to %s", name, collectionActivityLabel(before), collectionActivityLabel(after)))
	}
	if before.StatusID != after.StatusID {
		changes = append(changes, statusActivitySummary(after))
	}
	if before.AssigneeID != after.AssigneeID {
		changes = append(changes, assignmentActivitySummary(before, after, forAssignee))
	}
	if before.AssetTypeID != after.AssetTypeID {
		changes = append(changes, fmt.Sprintf("changed asset type of %s from %s to %s", name,
			activityLabel(before.AssetTypeName, "unknown type"), activityLabel(after.AssetTypeName, "unknown type")))
	}
	if before.IsResource != after.IsResource {
		if after.IsResource {
			changes = append(changes, fmt.Sprintf("changed %s from task to resource", name))
		} else {
			changes = append(changes, fmt.Sprintf("changed %s from resource to task", name))
		}
	}
	if before.Trashed != after.Trashed {
		if after.Trashed {
			changes = append(changes, fmt.Sprintf("moved %s to trash", name))
		} else {
			changes = append(changes, fmt.Sprintf("restored %s", name))
		}
	}
	if before.Description != after.Description {
		changes = append(changes, fmt.Sprintf("updated description of %s", name))
	}
	if before.Extension != after.Extension {
		changes = append(changes, fmt.Sprintf("changed file extension of %s", name))
	}
	if before.IsLink != after.IsLink || before.Pointer != after.Pointer {
		changes = append(changes, fmt.Sprintf("updated link for %s", name))
	}
	if before.PreviewID != after.PreviewID {
		changes = append(changes, fmt.Sprintf("updated preview of %s", name))
	}
	return strings.Join(changes, " and ")
}

func statusActivitySummary(asset assetActivityState) string {
	status := strings.ToUpper(activityLabel(asset.StatusShortName, activityLabel(asset.StatusName, "unknown status")))
	status = strings.NewReplacer("[", "", "]", "").Replace(status)
	return fmt.Sprintf("changed the status of %s to [%s]", asset.Name, status)
}

func assignmentActivitySummary(before, after assetActivityState, forAssignee bool) string {
	previous := activityLabel(before.AssigneeName, "previous assignee")
	current := activityLabel(after.AssigneeName, "new assignee")
	if after.AssigneeID == "" {
		return fmt.Sprintf("removed %s as assignee of %s", previous, after.Name)
	}
	if forAssignee {
		return fmt.Sprintf("assigned %s to you", after.Name)
	}
	if before.AssigneeID == "" {
		return fmt.Sprintf("assigned %s to %s", after.Name, current)
	}
	return fmt.Sprintf("changed assignee of %s from %s to %s", after.Name, previous, current)
}

// RecordActivity persists the captured semantic events before the project commit.
func RecordActivity(tx *sqlx.Tx, actorID, actorName string, snapshot interface {
	Events(*sqlx.Tx) ([]AssetActivityEvent, error)
}) ([]AssetActivityEvent, error) {
	events, err := snapshot.Events(tx)
	if err != nil {
		return nil, err
	}
	if syncSnapshot, ok := snapshot.(SyncActivitySnapshot); ok {
		if len(syncSnapshot.checkpointIDs) > 0 {
			for _, id := range syncSnapshot.checkpointIDs {
				if err := projectactivity.Append(tx, projectactivity.Event{ActorID: actorID, Kind: CheckpointCreatedEvent, CheckpointID: id}); err != nil {
					return nil, err
				}
			}
		}
		if err := syncSnapshot.collections.Record(tx, actorID, actorName); err != nil {
			return nil, err
		}
	}
	if len(events) == 0 {
		return events, nil
	}
	for _, event := range events {
		if event.Kind == CheckpointCreatedEvent {
			continue
		}
		if err := projectactivity.Append(tx, projectactivity.Event{
			ActorID: actorID, ActorName: actorName, Kind: event.Kind,
			TargetType: "asset", TargetID: event.AssetID, CheckpointID: event.CheckpointID,
			Summary: event.Summary, PreviousAssigneeID: event.PreviousAssigneeID, AssigneeID: event.AssigneeID,
			PreviousStatusID: event.PreviousStatusID, StatusID: event.StatusID,
		}); err != nil {
			return nil, err
		}
	}
	return events, nil
}
