package replica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"clustta/internal/repository"
	"clustta/internal/repository/models"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/utils"
	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
)

var (
	ErrIdentity        = errors.New("replica project identity mismatch")
	ErrInvalidSnapshot = errors.New("invalid replica snapshot")
)

// Ancestors needed to navigate a visible asset do not grant access to siblings.
const visibleTree = `WITH RECURSIVE
 assets AS (
  SELECT a.id,a.collection_id,a.assignee_id FROM asset a LEFT JOIN status s ON a.status_id=s.id
  WHERE (?1 OR a.trashed=0) AND (?2 OR lower(coalesce(s.name,''))!='done')
 ),
 collections AS (SELECT id,parent_id,is_shared FROM collection WHERE ?3 OR trashed=0),
 reachable(kind,id) AS (
  SELECT 'a',id FROM assets WHERE ?1 OR assignee_id=?4
  UNION SELECT 'c',c.id FROM collections c WHERE c.is_shared OR EXISTS
   (SELECT 1 FROM collection_assignee ca WHERE ca.collection_id=c.id AND ca.assignee_id=?4)
  UNION SELECT 'c',c.id FROM collections c JOIN reachable r ON r.kind='c' AND c.parent_id=r.id
  UNION SELECT 'a',a.id FROM assets a JOIN reachable r ON r.kind='c' AND a.collection_id=r.id
  UNION SELECT 'a',a.id FROM reachable r JOIN asset_dependency d ON r.kind='a' AND d.asset_id=r.id JOIN assets a ON a.id=d.dependency_id
  UNION SELECT 'c',c.id FROM reachable r JOIN collection_dependency d ON r.kind='a' AND d.asset_id=r.id JOIN collections c ON c.id=d.dependency_id
 ),
 folders(id) AS (
  SELECT id FROM collections WHERE ?3
  UNION SELECT id FROM reachable WHERE kind='c'
  UNION SELECT c.id FROM reachable r JOIN assets a ON r.kind='a' AND a.id=r.id JOIN collections c ON c.id=a.collection_id
  UNION SELECT c.parent_id FROM collections c JOIN folders f ON c.id=f.id WHERE c.parent_id!=''
 )
 SELECT kind,id FROM reachable WHERE kind='a' UNION ALL SELECT 'c',id FROM folders`

type visibility struct {
	role                models.Role
	assets, collections string
}

func readVisibility(ctx context.Context, tx *sqlx.Tx, subject string, role models.Role) (visibility, error) {
	v := visibility{role: role}
	rows, err := tx.QueryxContext(ctx, visibleTree, role.ViewAsset, role.ViewDoneAsset, role.ViewCollection, subject)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	assets, collections := []string{}, []string{}
	for rows.Next() {
		var kind, id string
		if err := rows.Scan(&kind, &id); err != nil {
			return v, err
		}
		if kind == "a" {
			assets = append(assets, id)
		} else {
			collections = append(collections, id)
		}
	}
	if err := rows.Err(); err != nil {
		return v, err
	}
	a, err := json.Marshal(assets)
	if err != nil {
		return v, err
	}
	c, err := json.Marshal(collections)
	if err != nil {
		return v, err
	}
	v.assets, v.collections = string(a), string(c)
	return v, nil
}

func (v visibility) filter(scope string) (string, []any) {
	const inSet = " IN (SELECT value FROM json_each(?))"
	switch scope {
	case "asset":
		return "id" + inSet, []any{v.assets}
	case "collection":
		return "id" + inSet, []any{v.collections}
	case "asset_dependency":
		return "asset_id" + inSet + " AND dependency_id" + inSet, []any{v.assets, v.assets}
	case "collection_dependency":
		return "asset_id" + inSet + " AND dependency_id" + inSet, []any{v.assets, v.collections}
	case "asset_tag":
		return "asset_id" + inSet, []any{v.assets}
	case "asset_checkpoint":
		return "(? AND asset_id" + inSet + ") OR id IN (" +
			"SELECT d.checkpoint_id FROM asset_dependency d WHERE d.checkpoint_id IS NOT NULL AND d.checkpoint_id != '' AND d.asset_id" + inSet + " AND d.dependency_id" + inSet +
			" UNION SELECT act.checkpoint_id FROM asset_dependency d JOIN asset_checkpoint_tag act ON act.id = d.asset_checkpoint_tag_id WHERE d.asset_checkpoint_tag_id IS NOT NULL AND d.asset_checkpoint_tag_id != '' AND d.asset_id" + inSet + " AND d.dependency_id" + inSet +
			")", []any{v.role.ViewCheckpoint, v.assets, v.assets, v.assets, v.assets, v.assets}
	case "asset_checkpoint_tag":
		return "(? AND asset_id" + inSet + ") OR id IN (" +
			"SELECT d.asset_checkpoint_tag_id FROM asset_dependency d WHERE d.asset_checkpoint_tag_id IS NOT NULL AND d.asset_checkpoint_tag_id != '' AND d.asset_id" + inSet + " AND d.dependency_id" + inSet +
			")", []any{v.role.ViewCheckpoint, v.assets, v.assets, v.assets}
	case "collection_assignee":
		return "collection_id" + inSet, []any{v.collections}
	case "template":
		return "?", []any{v.role.ViewTemplate || v.role.CreateAsset}
	case "workflow", "workflow_link", "workflow_collection", "workflow_asset":
		return "?", []any{v.role.CreateAsset}
	case "integration_project":
		return "?", []any{v.role.ManageIntegrations}
	case "integration_asset_mapping":
		return "? AND asset_id" + inSet, []any{v.role.ManageIntegrations, v.assets}
	case "integration_collection_mapping":
		return "? AND collection_id" + inSet, []any{v.role.ManageIntegrations, v.collections}
	default:
		return "1", nil
	}
}

func Snapshot(ctx context.Context, tx *sqlx.Tx, expectedID, subject string) (*pb.ReplicaChangesResponse, error) {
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
	v, err := readVisibility(ctx, tx, subject, member.Role)
	if err != nil {
		return nil, err
	}
	data := &pb.ProjectData{}
	snapshot := &pb.ReplicaChangesResponse{
		ContractVersion:   ContractVersion,
		ProjectId:         id,
		VisibilitySubject: subject,
		SyncToken:         token,
		Mode:              pb.ReplicaChangesMode_REPLICA_CHANGES_MODE_SNAPSHOT,
		Data:              data,
	}
	remaining := MaxMetadataBytes
	visible := map[string]map[string]bool{}
	for _, t := range tables {
		predicate, args := v.filter(t.name)
		if err := readTable(ctx, tx, data, t, predicate, args, &remaining); err != nil {
			return nil, fmt.Errorf("read %s: %w", t.name, err)
		}
		msg := data.ProtoReflect()
		list := msg.Get(msg.Descriptor().Fields().ByNumber(t.field)).List()
		visible[t.name] = map[string]bool{}
		snapshot.CompleteScopes = append(snapshot.CompleteScopes, t.name)
		for i := 0; i < list.Len(); i++ {
			row := list.Get(i).Message()
			id := row.Get(row.Descriptor().Fields().ByName("id")).String()
			if id == "" {
				return nil, fmt.Errorf("%w: empty %s identity", ErrInvalidSnapshot, t.name)
			}
			visible[t.name][id] = true
			snapshot.VisibleEntities = append(snapshot.VisibleEntities, &pb.ReplicaEntityKey{Scope: t.name, Id: id})
		}
	}
	tombs, err := repository.GetTombs(tx)
	if err != nil {
		return nil, err
	}
	for _, t := range tombs {
		ids, ok := visible[t.TableName]
		if !ok {
			continue
		}
		if ids[t.Id] {
			log.Printf("replica snapshot: ignoring stale %s tomb %s for live row", t.TableName, t.Id)
			continue
		}
		if hasFullVisibility(v.role) {
			snapshot.Deletions = append(snapshot.Deletions, &pb.Tomb{TableName: t.TableName, Id: t.Id, Mtime: int64(t.Mtime)})
		}
	}
	for _, role := range data.Roles {
		if role.Id == member.RoleId {
			snapshot.EffectiveRole = role
			break
		}
	}
	if snapshot.EffectiveRole == nil {
		return nil, fmt.Errorf("%w: missing effective role", ErrInvalidSnapshot)
	}
	name, err := utils.GetProjectName(tx)
	if err != nil {
		return nil, err
	}
	icon, err := utils.GetProjectIcon(tx)
	if err != nil {
		return nil, err
	}
	snapshot.Settings, err = snapshotSettings(tx, map[string][]byte{"project_name": []byte(name), "project_icon": []byte(icon), "ignore_list": []byte("[]"), "is_closed": []byte("0")})
	if err != nil {
		return nil, err
	}
	snapshot.Cursor, err = cursorForSnapshot(tx, id, subject, member.RoleId, member.Role)
	if err != nil {
		return nil, err
	}
	if proto.Size(snapshot) > MaxMetadataBytes {
		return nil, fmt.Errorf("%w: replica snapshot exceeds metadata limit", ErrInvalidSnapshot)
	}
	return snapshot, nil
}

// ActivityVisibility returns the same target visibility used for replica reads.
func ActivityVisibility(ctx context.Context, tx *sqlx.Tx, subject string, role models.Role) (string, string, error) {
	visible, err := readVisibility(ctx, tx, subject, role)
	return visible.assets, visible.collections, err
}
