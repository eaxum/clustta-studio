package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"clustta/internal/repository"
	"clustta/internal/repository/models"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/utils"

	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
)

const (
	changelogCursorVersion = 1
	maxIncrementalEntities = 2000
)

type changelogCursor struct {
	Version    int    `json:"v"`
	ProjectID  string `json:"p"`
	Generation string `json:"g"`
	Seq        int64  `json:"s"`
	ScopeHash  string `json:"h"`
}

type changelogRow struct {
	TableName string `db:"table_name"`
	EntityID  string `db:"entity_id"`
	Mtime     int64  `db:"mtime"`
}

type coalescedChange struct {
	mtime int64
}

func changelogTableExists(tx *sqlx.Tx) (bool, error) {
	var count int
	if err := tx.Get(&count, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'project_changelog'"); err != nil {
		return false, err
	}
	return count > 0, nil
}

func readChangelogMeta(tx *sqlx.Tx) (generation string, minSeq, headSeq int64, ok bool, err error) {
	exists, err := changelogTableExists(tx)
	if err != nil || !exists {
		return "", 0, 0, false, err
	}
	err = tx.Get(&generation, "SELECT value FROM config WHERE name = 'changelog_generation'")
	if errors.Is(err, sql.ErrNoRows) || generation == "" {
		return "", 0, 0, false, nil
	}
	if err != nil {
		return "", 0, 0, false, err
	}
	var minSeqStr string
	if err := tx.Get(&minSeqStr, "SELECT value FROM config WHERE name = 'changelog_min_seq'"); err == nil && minSeqStr != "" {
		parsed, parseErr := strconv.ParseInt(minSeqStr, 10, 64)
		if parseErr != nil {
			return "", 0, 0, false, fmt.Errorf("invalid changelog_min_seq %q: %w", minSeqStr, parseErr)
		}
		minSeq = parsed
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, false, err
	}
	if err := tx.Get(&headSeq, "SELECT COALESCE(MAX(seq), 0) FROM project_changelog"); err != nil {
		return "", 0, 0, false, err
	}
	return generation, minSeq, headSeq, true, nil
}

func scopeHashForMember(subject, roleID string, role models.Role) (string, error) {
	roleJSON, err := json.Marshal(role)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(subject + "\n" + roleID + "\n" + string(roleJSON)))
	return hex.EncodeToString(sum[:]), nil
}

func encodeCursor(projectID, generation string, seq int64, scopeHash string) (string, error) {
	raw, err := json.Marshal(changelogCursor{
		Version:    changelogCursorVersion,
		ProjectID:  projectID,
		Generation: generation,
		Seq:        seq,
		ScopeHash:  scopeHash,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeCursor(raw string) (changelogCursor, bool) {
	if raw == "" {
		return changelogCursor{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return changelogCursor{}, false
	}
	var cursor changelogCursor
	if err := json.Unmarshal(data, &cursor); err != nil {
		return changelogCursor{}, false
	}
	if cursor.Version != changelogCursorVersion || cursor.ProjectID == "" || cursor.Generation == "" || cursor.ScopeHash == "" || cursor.Seq < 0 {
		return changelogCursor{}, false
	}
	return cursor, true
}

func hasFullVisibility(role models.Role) bool {
	return role.ProjectWideScope &&
		role.ViewCollection &&
		role.ViewAsset &&
		role.ViewDoneAsset &&
		role.ViewCheckpoint &&
		role.ViewTemplate &&
		role.CreateAsset &&
		role.ManageIntegrations
}

func cursorForSnapshot(tx *sqlx.Tx, projectID, subject, roleID string, role models.Role) (string, error) {
	gen, _, headSeq, ok, err := readChangelogMeta(tx)
	if err != nil || !ok {
		return "", err
	}
	hash, err := scopeHashForMember(subject, roleID, role)
	if err != nil {
		return "", err
	}
	return encodeCursor(projectID, gen, headSeq, hash)
}

func restrictedSafeScope(name string) bool {
	switch name {
	case "config", "tag", "asset_type", "collection_type", "dependency_type":
		return true
	default:
		return false
	}
}

func scopeNeedsVisibilityTree(name string) bool {
	switch name {
	case "asset", "collection", "asset_dependency", "collection_dependency",
		"asset_tag", "asset_checkpoint", "asset_checkpoint_tag",
		"collection_assignee", "integration_asset_mapping", "integration_collection_mapping":
		return true
	default:
		return false
	}
}

// Changes returns an up-to-date marker, coalesced incremental metadata delta,
// or full authorized snapshot anchored to the current changelog cursor.
func Changes(ctx context.Context, tx *sqlx.Tx, expectedID, subject, rawCursor string) (*pb.ReplicaChangesResponse, error) {
	id, err := utils.GetProjectId(tx)
	if err != nil {
		return nil, err
	}
	if id == "" || (expectedID != "" && expectedID != id) {
		return nil, ErrIdentity
	}
	token, err := utils.GetProjectSyncToken(tx)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, fmt.Errorf("%w: missing project revision", ErrInvalidSnapshot)
	}
	member, err := repository.GetUser(tx, subject)
	if err != nil {
		return nil, err
	}
	gen, minSeq, headSeq, ok, err := readChangelogMeta(tx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return Snapshot(ctx, tx, expectedID, subject)
	}
	scopeHash, err := scopeHashForMember(subject, member.RoleId, member.Role)
	if err != nil {
		return nil, err
	}
	cursor, valid := decodeCursor(rawCursor)
	if !valid ||
		cursor.ProjectID != id ||
		cursor.Generation != gen ||
		cursor.ScopeHash != scopeHash ||
		cursor.Seq < minSeq ||
		cursor.Seq > headSeq {
		return Snapshot(ctx, tx, expectedID, subject)
	}
	if cursor.Seq == headSeq {
		return &pb.ReplicaChangesResponse{
			ContractVersion:   ContractVersion,
			ProjectId:         id,
			VisibilitySubject: subject,
			SyncToken:         token,
			Cursor:            rawCursor,
			Mode:              pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_UP_TO_DATE,
		}, nil
	}

	entries := []changelogRow{}
	if err := tx.SelectContext(ctx, &entries, `
		SELECT table_name, entity_id, mtime
		FROM (
			SELECT table_name, entity_id, mtime, MAX(seq)
			FROM project_changelog
			WHERE seq > ? AND seq <= ?
			GROUP BY table_name, entity_id
		)
		LIMIT ?
	`, cursor.Seq, headSeq, maxIncrementalEntities+1); err != nil {
		return nil, err
	}
	if len(entries) > maxIncrementalEntities {
		return Snapshot(ctx, tx, expectedID, subject)
	}

	fullVis := hasFullVisibility(member.Role)
	byTable := map[string]map[string]coalescedChange{}
	needsTree := false
	for _, entry := range entries {
		if !fullVis && !restrictedSafeScope(entry.TableName) {
			return Snapshot(ctx, tx, expectedID, subject)
		}
		if scopeNeedsVisibilityTree(entry.TableName) {
			needsTree = true
		}
		tableMap := byTable[entry.TableName]
		if tableMap == nil {
			tableMap = map[string]coalescedChange{}
			byTable[entry.TableName] = tableMap
		}
		tableMap[entry.EntityID] = coalescedChange{mtime: entry.Mtime}
	}

	var v visibility
	if needsTree {
		v, err = readVisibility(ctx, tx, subject, member.Role)
		if err != nil {
			return nil, err
		}
	} else {
		v = visibility{role: member.Role}
	}
	nextCursor, err := encodeCursor(id, gen, headSeq, scopeHash)
	if err != nil {
		return nil, err
	}
	data := &pb.ProjectData{}
	resp := &pb.ReplicaChangesResponse{
		ContractVersion:   ContractVersion,
		ProjectId:         id,
		VisibilitySubject: subject,
		SyncToken:         token,
		Cursor:            nextCursor,
		Mode:              pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_INCREMENTAL,
		Data:              data,
	}

	remaining := MaxMetadataBytes
	for _, t := range tables {
		changes := byTable[t.name]
		if len(changes) == 0 {
			continue
		}
		ids := make([]string, 0, len(changes))
		for entityID := range changes {
			ids = append(ids, entityID)
		}
		idsJSON, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		predicate, args := v.filter(t.name)
		queryPredicate := "id IN (SELECT value FROM json_each(?)) AND (" + predicate + ")"
		queryArgs := append([]any{string(idsJSON)}, args...)
		if err := readTable(ctx, tx, data, t, queryPredicate, queryArgs, &remaining); err != nil {
			return nil, fmt.Errorf("read incremental %s: %w", t.name, err)
		}
		msg := data.ProtoReflect()
		list := msg.Get(msg.Descriptor().Fields().ByNumber(t.field)).List()
		visibleIDs := make(map[string]bool, list.Len())
		for i := 0; i < list.Len(); i++ {
			row := list.Get(i).Message()
			visibleIDs[row.Get(row.Descriptor().Fields().ByName("id")).String()] = true
		}
		for entityID, change := range changes {
			if visibleIDs[entityID] {
				continue
			}
			var exists int
			if err := tx.GetContext(ctx, &exists, "SELECT COUNT(*) FROM "+t.name+" WHERE id = ?", entityID); err != nil {
				return nil, err
			}
			if exists > 0 {
				return Snapshot(ctx, tx, expectedID, subject)
			}
			mtime := change.mtime
			var tombMtime int64
			if err := tx.GetContext(ctx, &tombMtime, "SELECT mtime FROM tomb WHERE table_name = ? AND id = ?", t.name, entityID); err == nil {
				mtime = tombMtime
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			resp.Deletions = append(resp.Deletions, &pb.Tomb{TableName: t.name, Id: entityID, Mtime: mtime})
		}
	}

	if configChanges := byTable["config"]; len(configChanges) > 0 {
		keys := make([]string, 0, len(configChanges))
		defaults := map[string][]byte{"ignore_list": []byte("[]"), "is_closed": []byte("0")}
		for key := range configChanges {
			keys = append(keys, key)
			if key == "project_name" {
				name, err := utils.GetProjectName(tx)
				if err != nil {
					return nil, err
				}
				defaults["project_name"] = []byte(name)
			} else if key == "project_icon" {
				icon, err := utils.GetProjectIcon(tx)
				if err != nil {
					return nil, err
				}
				defaults["project_icon"] = []byte(icon)
			}
		}
		resp.Settings, err = readSettingsForKeys(tx, keys, defaults)
		if err != nil {
			return nil, err
		}
	}

	if proto.Size(resp) > MaxMetadataBytes {
		return Snapshot(ctx, tx, expectedID, subject)
	}
	return resp, nil
}
