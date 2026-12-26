package sync_service

import (
	"bytes"
	"clustta/internal/auth_service"
	"clustta/internal/chunk_service"
	"clustta/internal/constants"
	"clustta/internal/error_service"
	"clustta/internal/repository"
	"clustta/internal/repository/models"
	"clustta/internal/repository/repositorypb"
	"clustta/internal/utils"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/DataDog/zstd"
	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
)

type ConflictInfo struct {
	Type       string `json:"type"`        // "collection", "asset", or "asset_checkpoint_tag"
	LocalId    string `json:"local_id"`    // ID client tried to push
	ExistingId string `json:"existing_id"` // ID that already exists on server
	Name       string `json:"name"`        // The conflicting name
	ParentId   string `json:"parent_id"`   // Parent collection ID (or collection_id for assets)
	Extension  string `json:"extension"`   // For assets only
}

type WriteResult struct {
	Success   bool           `json:"success"`
	Conflicts []ConflictInfo `json:"conflicts,omitempty"`
}

type ProjectData struct {
	ProjectPreview         string                        `json:"project_preview"`
	ProjectConfigs         []repository.ProjectConfig    `json:"project_configs"`
	Assets                 []models.Asset                `json:"assets"`
	AssetTypes             []models.AssetType            `json:"asset_types"`
	AssetsCheckpoints      []models.Checkpoint           `json:"assets_checkpoints"`
	AssetCheckpointTags    []models.AssetCheckpointTag   `json:"asset_checkpoint_tags"`
	AssetDependencies      []models.AssetDependency      `json:"asset_dependencies"`
	CollectionDependencies []models.CollectionDependency `json:"collection_dependencies"`

	Statuses        []models.Status         `json:"statuses"`
	DependencyTypes []models.DependencyType `json:"dependency_types"`

	Users []models.User `json:"users"`
	Roles []models.Role `json:"roles"`

	CollectionTypes     []models.CollectionType     `json:"collection_types"`
	Collections         []models.Collection         `json:"collections"`
	CollectionAssignees []models.CollectionAssignee `json:"collection_assignees"`

	Templates  []models.Template `json:"templates"`
	Tags       []models.Tag      `json:"tags"`
	AssetsTags []models.AssetTag `json:"assets_tags"`

	Workflows           []models.Workflow           `json:"workflows"`
	WorkflowLinks       []models.WorkflowLink       `json:"workflow_links"`
	WorkflowCollections []models.WorkflowCollection `json:"workflow_collections"`
	WorkflowAssets      []models.WorkflowAsset      `json:"workflow_assets"`

	Tombs []repository.Tomb `json:"tomb"`

	IntegrationProjects           []models.IntegrationProject           `json:"integration_projects"`
	IntegrationCollectionMappings []models.IntegrationCollectionMapping `json:"integration_collection_mappings"`
	IntegrationAssetMappings      []models.IntegrationAssetMapping      `json:"integration_asset_mappings"`
}

func setSyncTrashState(tx *sqlx.Tx, tableName, id string, trashed bool, mtime int) error {
	queries := map[string]string{
		"asset":      "UPDATE asset SET trashed = ?, mtime = ? WHERE id = ?",
		"collection": "UPDATE collection SET trashed = ?, mtime = ? WHERE id = ?",
		"template":   "UPDATE template SET trashed = ?, mtime = ? WHERE id = ?",
	}
	query, ok := queries[tableName]
	if !ok {
		return fmt.Errorf("unsupported trash table %q", tableName)
	}
	_, err := tx.Exec(query, trashed, mtime, id)
	return err
}

func (d *ProjectData) IsEmpty() bool {
	return len(d.Assets) == 0 &&
		len(d.AssetTypes) == 0 &&
		len(d.AssetsCheckpoints) == 0 &&
		len(d.AssetCheckpointTags) == 0 &&
		len(d.AssetDependencies) == 0 &&
		len(d.CollectionDependencies) == 0 &&
		len(d.CollectionTypes) == 0 &&
		len(d.Collections) == 0 &&
		len(d.CollectionAssignees) == 0 &&
		len(d.Templates) == 0 &&
		len(d.Tags) == 0 &&
		len(d.AssetsTags) == 0 &&
		len(d.Statuses) == 0 &&
		len(d.DependencyTypes) == 0 &&
		len(d.Users) == 0 &&
		len(d.Roles) == 0 &&
		len(d.Workflows) == 0 &&
		len(d.WorkflowLinks) == 0 &&
		len(d.WorkflowCollections) == 0 &&
		len(d.WorkflowAssets) == 0 &&
		len(d.Tombs) == 0 &&
		len(d.IntegrationProjects) == 0 &&
		len(d.IntegrationCollectionMappings) == 0 &&
		len(d.IntegrationAssetMappings) == 0 &&
		len(d.ProjectConfigs) == 0 &&
		d.ProjectPreview == ""
}

// CheckForConflicts checks for collection and asset name conflicts before writing data.
// Returns a WriteResult with any conflicts found. If conflicts exist, data should NOT be written.
func CheckForConflicts(tx *sqlx.Tx, data ProjectData) (*WriteResult, error) {
	result := &WriteResult{Success: true, Conflicts: []ConflictInfo{}}

	tombItems := make(map[string]bool)
	tombedItems, err := repository.GetTombedItems(tx)
	if err != nil {
		return nil, err
	}
	for _, tombItem := range tombedItems {
		tombItems[tombItem] = true
	}

	localCollections, err := repository.GetSimpleCollections(tx)
	if err != nil {
		return nil, err
	}

	localCollectionsIndex := make(map[string]bool)
	for _, collection := range localCollections {
		localCollectionsIndex[collection.Id] = true
	}

	entityByNameParent := make(map[string]string)
	for _, collection := range localCollections {
		key := strings.ToLower(collection.Name) + "|" + collection.ParentId
		entityByNameParent[key] = collection.Id
	}

	conflictIdMap := make(map[string]string)

	for _, collection := range data.Collections {
		if tombItems[collection.Id] {
			continue
		}
		if localCollectionsIndex[collection.Id] {
			continue
		}

		resolvedParentId := collection.ParentId
		if mappedParentId, exists := conflictIdMap[collection.ParentId]; exists {
			resolvedParentId = mappedParentId
		}

		key := strings.ToLower(collection.Name) + "|" + resolvedParentId
		if existingId, hasConflict := entityByNameParent[key]; hasConflict {
			result.Conflicts = append(result.Conflicts, ConflictInfo{
				Type:       "collection",
				LocalId:    collection.Id,
				ExistingId: existingId,
				Name:       collection.Name,
				ParentId:   collection.ParentId,
			})
			conflictIdMap[collection.Id] = existingId
		}
	}

	localAssets, err := repository.GetSimpleAssets(tx)
	if err != nil {
		return nil, err
	}

	localAssetsIndex := make(map[string]bool)
	for _, asset := range localAssets {
		localAssetsIndex[asset.Id] = true
	}

	assetByKey := make(map[string]string)
	for _, asset := range localAssets {
		key := strings.ToLower(asset.Name) + "|" + asset.CollectionId + "|" + asset.Extension
		assetByKey[key] = asset.Id
	}

	for _, asset := range data.Assets {
		if tombItems[asset.Id] {
			continue
		}
		if localAssetsIndex[asset.Id] {
			continue
		}

		resolvedCollectionId := asset.CollectionId
		if mappedCollectionId, exists := conflictIdMap[asset.CollectionId]; exists {
			resolvedCollectionId = mappedCollectionId
		}

		key := strings.ToLower(asset.Name) + "|" + resolvedCollectionId + "|" + asset.Extension
		if existingId, hasConflict := assetByKey[key]; hasConflict {
			result.Conflicts = append(result.Conflicts, ConflictInfo{
				Type:       "asset",
				LocalId:    asset.Id,
				ExistingId: existingId,
				Name:       asset.Name,
				ParentId:   asset.CollectionId,
				Extension:  asset.Extension,
			})
		}
	}

	checkpointTags := []models.AssetCheckpointTag{}
	if err = tx.Select(&checkpointTags, "SELECT * FROM asset_checkpoint_tag"); err != nil {
		return nil, err
	}
	checkpointTagIds := make(map[string]string, len(checkpointTags))
	for _, assignment := range checkpointTags {
		checkpointTagIds[assignment.AssetId+"|"+assignment.TagId] = assignment.Id
	}
	for _, assignment := range data.AssetCheckpointTags {
		existingId, exists := checkpointTagIds[assignment.AssetId+"|"+assignment.TagId]
		if !exists || existingId == assignment.Id {
			continue
		}
		result.Conflicts = append(result.Conflicts, ConflictInfo{
			Type:       "asset_checkpoint_tag",
			LocalId:    assignment.Id,
			ExistingId: existingId,
			ParentId:   assignment.AssetId,
		})
	}

	if len(result.Conflicts) > 0 {
		result.Success = false
	}

	return result, nil
}

func WriteProjectData(tx *sqlx.Tx, data ProjectData, strict bool) error {
	if err := repository.ApplySyncableProjectConfigs(tx, data.ProjectConfigs); err != nil {
		return err
	}

	// Sort
	sortedCollections, err := repository.TopologicalSort(data.Collections)
	if err != nil {
		return err
	}
	data.Collections = sortedCollections

	tombItems := make(map[string]bool)
	tombedItems, err := repository.GetTombedItems(tx)
	if err != nil {
		return err
	}
	for _, tombItem := range tombedItems {
		tombItems[tombItem] = true
	}

	chunks := []string{}
	for _, AssetCheckpoint := range data.AssetsCheckpoints {
		chunksString := AssetCheckpoint.Chunks
		chunkHashes := strings.Split(chunksString, ",")
		for _, chunkHash := range chunkHashes {
			if !utils.Contains(chunks, chunkHash) {
				chunks = append(chunks, chunkHash)
			}
		}
	}
	for _, Template := range data.Templates {
		chunksString := Template.Chunks
		chunkHashes := strings.Split(chunksString, ",")
		for _, chunkHash := range chunkHashes {
			if !utils.Contains(chunks, chunkHash) {
				chunks = append(chunks, chunkHash)
			}
		}
	}
	if strict {
		missingChunks, err := chunk_service.GetNonExistingChunks(tx, chunks)
		if err != nil {
			return err
		}
		if len(missingChunks) != 0 {
			return errors.New("data have missing chunks")
		}
	}

	previewIds := []string{}
	if data.ProjectPreview != "" && !utils.Contains(previewIds, data.ProjectPreview) {
		previewIds = append(previewIds, data.ProjectPreview)
	}

	for _, asset := range data.Assets {
		if asset.PreviewId != "" && !utils.Contains(previewIds, asset.PreviewId) {
			previewIds = append(previewIds, asset.PreviewId)
		}
	}
	for _, collection := range data.Collections {
		if collection.PreviewId != "" && !utils.Contains(previewIds, collection.PreviewId) {
			previewIds = append(previewIds, collection.PreviewId)
		}
	}
	for _, assetCheckpoint := range data.AssetsCheckpoints {
		if assetCheckpoint.PreviewId != "" && !utils.Contains(previewIds, assetCheckpoint.PreviewId) {
			previewIds = append(previewIds, assetCheckpoint.PreviewId)
		}
	}

	missingPreviews, err := repository.GetNonExistingPreviews(tx, previewIds)
	if err != nil {
		return err
	}
	if len(missingPreviews) != 0 {
		return errors.New("data have missing previews")
	}

	if data.ProjectPreview != "" {
		_, err = tx.Exec(`
		INSERT INTO config (name, value, mtime, synced)
		VALUES ('project_preview', $1, $2, 1)
		ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, mtime = EXCLUDED.mtime, synced = 1
	`, data.ProjectPreview, utils.GetEpochTime())
	}

	for _, role := range data.Roles {
		if tombItems[role.Id] {
			continue
		}
		roleAttributes := models.RoleAttributes{
			ViewCollection:   role.ViewCollection,
			CreateCollection: role.CreateCollection,
			UpdateCollection: role.UpdateCollection,
			DeleteCollection: role.DeleteCollection,

			ViewAsset:   role.ViewAsset,
			CreateAsset: role.CreateAsset,
			UpdateAsset: role.UpdateAsset,
			DeleteAsset: role.DeleteAsset,

			ViewTemplate:   role.ViewTemplate,
			CreateTemplate: role.CreateTemplate,
			UpdateTemplate: role.UpdateTemplate,
			DeleteTemplate: role.DeleteTemplate,

			ViewCheckpoint:   role.ViewCheckpoint,
			CreateCheckpoint: role.CreateCheckpoint,
			DeleteCheckpoint: role.DeleteCheckpoint,

			PullChunk: role.PullChunk,

			AssignAsset:   role.AssignAsset,
			UnassignAsset: role.UnassignAsset,

			AddUser:    role.AddUser,
			RemoveUser: role.RemoveUser,
			ChangeRole: role.ChangeRole,

			ChangeStatus:   role.ChangeStatus,
			SetDoneAsset:   role.SetDoneAsset,
			SetRetakeAsset: role.SetRetakeAsset,

			ViewDoneAsset: role.ViewDoneAsset,

			ManageDependencies: role.ManageDependencies,
			ManageShareLinks:   role.ManageShareLinks,

			ManageCollectionTypes: role.ManageCollectionTypes,
			ManageAssetTypes:      role.ManageAssetTypes,
			ManageDependencyTypes: role.ManageDependencyTypes,
			ManageStatuses:        role.ManageStatuses,
			ManageTags:            role.ManageTags,
			ManageWorkflows:       role.ManageWorkflows,
			ManageIntegrations:    role.ManageIntegrations,
			ManageProjectSettings: role.ManageProjectSettings,
			ManageRoles:           role.ManageRoles,
			ProjectWideScope:      role.ProjectWideScope,
			PurgeTrash:            role.PurgeTrash,
		}
		localRole, err := repository.GetRole(tx, role.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrRoleNotFound) {
				_, err := repository.CreateRole(tx, role.Id, role.Name, roleAttributes)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localRole.MTime < role.MTime {
				_, err = repository.UpdateRole(tx, role.Id, role.Name, roleAttributes)
				if err != nil {
					return err
				}
			}
		}

	}
	for _, user := range data.Users {
		// if tombItems[user.Id] {
		// 	continue
		// }

		localUser, err := repository.GetUser(tx, user.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrUserNotFound) {
				_, err := repository.AddKnownUser(
					tx, user.Id, user.Email, user.Username,
					user.FirstName, user.LastName, user.RoleId, user.Photo, false)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if err := repository.RemoveItemFromTomb(tx, user.Id, "user"); err != nil {
				return err
			}
			if localUser.MTime < user.MTime {
				if localUser.RoleId != user.RoleId {
					err = repository.ChangeUserRole(tx, user.Id, user.RoleId)
					if err != nil {
						return err
					}
				}
			}
		}
	}

	for _, collectionType := range data.CollectionTypes {
		if tombItems[collectionType.Id] {
			continue
		}
		localCollectionType, err := repository.GetCollectionType(tx, collectionType.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrCollectionTypeNotFound) {
				// Check if a local type with the same name or icon already exists
				existing, nameErr := repository.GetCollectionTypeByName(tx, collectionType.Name)
				if nameErr == nil {
					if existing.MTime < collectionType.MTime {
						_, err = repository.UpdateCollectionType(tx, existing.Id, collectionType.Name, collectionType.Icon)
						if err != nil {
							return err
						}
					}
					continue
				}
				existing, iconErr := repository.GetCollectionTypeByIcon(tx, collectionType.Icon)
				if iconErr == nil {
					if existing.MTime < collectionType.MTime {
						_, err = repository.UpdateCollectionType(tx, existing.Id, collectionType.Name, collectionType.Icon)
						if err != nil {
							return err
						}
					}
					continue
				}
				_, err = repository.CreateCollectionType(
					tx, collectionType.Id, collectionType.Name, collectionType.Icon)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localCollectionType.MTime < collectionType.MTime {
				_, err = repository.UpdateCollectionType(tx, collectionType.Id, collectionType.Name, collectionType.Icon)
				if err != nil {
					return err
				}
			}
		}

	}
	for _, assetType := range data.AssetTypes {
		if tombItems[assetType.Id] {
			continue
		}
		localAssetType, err := repository.GetAssetType(tx, assetType.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrAssetTypeNotFound) {
				// Check if a local type with the same name or icon already exists
				existing, nameErr := repository.GetAssetTypeByName(tx, assetType.Name)
				if nameErr == nil {
					if existing.MTime < assetType.MTime {
						_, err = repository.UpdateAssetType(tx, existing.Id, assetType.Name, assetType.Icon)
						if err != nil {
							return err
						}
					}
					continue
				}
				existing, iconErr := repository.GetAssetTypeByIcon(tx, assetType.Icon)
				if iconErr == nil {
					if existing.MTime < assetType.MTime {
						_, err = repository.UpdateAssetType(tx, existing.Id, assetType.Name, assetType.Icon)
						if err != nil {
							return err
						}
					}
					continue
				}
				_, err = repository.CreateAssetType(
					tx, assetType.Id, assetType.Name, assetType.Icon)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {

			if localAssetType.MTime < assetType.MTime {
				_, err = repository.UpdateAssetType(tx, assetType.Id, assetType.Name, assetType.Icon)
				if err != nil {
					return err
				}
			}
		}

	}
	for _, dependencyType := range data.DependencyTypes {
		if tombItems[dependencyType.Id] {
			continue
		}
		_, err = repository.GetDependencyType(tx, dependencyType.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrDependencyTypeNotFound) {
				_, err = repository.CreateDependencyType(
					tx, dependencyType.Id, dependencyType.Name)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		}
	}

	for _, status := range data.Statuses {
		if tombItems[status.Id] {
			continue
		}
		_, err = repository.GetStatus(tx, status.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrStatusNotFound) {
				_, err = repository.CreateStatus(
					tx, status.Id, status.Name, status.ShortName, status.Color)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		}
	}

	for _, tag := range data.Tags {
		if tombItems[tag.Id] {
			continue
		}
		_, err = repository.GetTag(tx, tag.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrTagNotFound) {
				_, err = repository.CreateTag(tx, tag.Id, tag.Name)
				if err != nil {
					return err
				}
			} else {

				return err
			}
		}
	}

	start := time.Now()
	localCollections, err := repository.GetSimpleCollections(tx)
	if err != nil {
		return err
	}
	localCollectionsIndex := make(map[string]int)
	for i, t := range localCollections {
		localCollectionsIndex[t.Id] = i
	}

	for _, collection := range data.Collections {
		if tombItems[collection.Id] {
			continue
		}
		i, exists := localCollectionsIndex[collection.Id]
		if !exists {
			fmt.Println("Creating: ", collection.Name)
			err = repository.AddCollection(
				tx, collection.Id, collection.Name, collection.Description, collection.CollectionTypeId, collection.ParentId, collection.PreviewId, collection.IsShared)
			if err != nil {
				if err.Error() == "parent collection not found" {
					continue
				}
				return err
			}
			if err = setSyncTrashState(tx, "collection", collection.Id, collection.Trashed, collection.MTime); err != nil {
				return err
			}
			continue
		}

		localCollection := localCollections[i]
		if localCollection.MTime < collection.MTime {

			parentId := collection.ParentId
			previewId := collection.PreviewId
			isShared := collection.IsShared
			collectionTypeId := collection.CollectionTypeId

			collection, err = repository.RenameCollection(tx, collection.Id, collection.Name)
			if err != nil {
				return err
			}

			collection.ParentId = parentId
			collection.PreviewId = previewId
			collection.IsShared = isShared
			collection.CollectionTypeId = collectionTypeId

			if localCollection.ParentId != collection.ParentId {
				err = repository.ChangeParent(tx, collection.Id, collection.ParentId)
				if err != nil {
					return err
				}
			}

			if localCollection.PreviewId != collection.PreviewId {
				err = repository.SetCollectionPreview(tx, collection.Id, "collection", collection.PreviewId)
				if err != nil {
					return err
				}
			}
			if localCollection.IsShared != collection.IsShared {
				err = repository.ChangeIsShared(tx, collection.Id, collection.IsShared)
				if err != nil {
					return err
				}
			}
			if localCollection.CollectionTypeId != collection.CollectionTypeId {
				err = repository.ChangeCollectionType(tx, collection.Id, collection.CollectionTypeId)
				if err != nil {
					return err
				}
			}
			if err = setSyncTrashState(tx, "collection", collection.Id, collection.Trashed, collection.MTime); err != nil {
				return err
			}

		}
	}
	elapsed := time.Since(start)
	fmt.Printf("collection write took %s\n", elapsed)

	for _, collectionAssignee := range data.CollectionAssignees {
		if tombItems[collectionAssignee.Id] {
			continue
		}
		_, err = repository.GetAssignee(tx, collectionAssignee.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrCollectionAssigneeNotFound) {
				err = repository.AddAssignee(
					tx, collectionAssignee.Id, collectionAssignee.CollectionId, collectionAssignee.AssigneeId)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		}
	}

	start = time.Now()
	localAssets, err := repository.GetSimpleAssets(tx)
	if err != nil {
		return err
	}
	localAssetsIndex := make(map[string]int)
	for i, t := range localAssets {
		localAssetsIndex[t.Id] = i
	}

	createAssetQuery := `
		INSERT INTO asset 
		(id, assignee_id, mtime, created_at, name, description, extension, asset_type_id, collection_id, is_resource, status_id, pointer, is_link, preview_id, trashed)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?);
	`
	createAssetStmt, err := tx.Prepare(createAssetQuery)
	if err != nil {
		return err
	}

	for _, asset := range data.Assets {
		if tombItems[asset.Id] {
			continue
		}

		i, exists := localAssetsIndex[asset.Id]
		if !exists {
			_, err := createAssetStmt.Exec(asset.Id, asset.AssigneeId, asset.MTime, asset.CreatedAt, asset.Name, asset.Description, asset.Extension, asset.AssetTypeId, asset.CollectionId, asset.IsResource, asset.StatusId, asset.Pointer, asset.IsLink, asset.PreviewId, asset.Trashed)
			if err != nil {
				return err
			}
			continue
		}

		localAsset := localAssets[i]
		if localAsset.MTime < asset.MTime {
			err := repository.UpdateSyncAsset(tx, asset.Id, asset.Name, asset.CollectionId, asset.AssetTypeId, asset.AssigneeId, asset.AssignerId, asset.StatusId, asset.PreviewId, asset.IsResource, asset.IsLink, asset.Pointer, []string{})
			if err != nil {
				return err
			}
			if err = setSyncTrashState(tx, "asset", asset.Id, asset.Trashed, asset.MTime); err != nil {
				return err
			}
		}
	}
	elapsed = time.Since(start)
	fmt.Printf("asset write took %s\n", elapsed)

	start = time.Now()
	checkpoints := make([]models.Checkpoint, 0, len(data.AssetsCheckpoints))
	for _, assetCheckpoint := range data.AssetsCheckpoints {
		if tombItems[assetCheckpoint.Id] {
			continue
		}
		checkpoints = append(checkpoints, assetCheckpoint)
	}
	if err = repository.SaveCheckpoints(tx, checkpoints, strict); err != nil {
		return err
	}
	elapsed = time.Since(start)
	fmt.Printf("checkpoint write took %s\n", elapsed)

	for _, assetTag := range data.AssetsTags {
		if tombItems[assetTag.Id] {
			continue
		}
		_, err = repository.GetAssetTag(tx, assetTag.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrAssetTagNotFound) {
				err = repository.AddTagToAssetById(tx, assetTag.Id, assetTag.AssetId, assetTag.TagId)
				if err != nil {
					if err.Error() == "UNIQUE constraint failed: asset_tag.asset_id, asset_tag.tag_id" {
						continue
					}
					return err
				}
			} else {
				return err
			}
		}
	}

	for _, assignment := range data.AssetCheckpointTags {
		if tombItems[assignment.Id] {
			continue
		}
		if err = repository.SaveAssetCheckpointTag(tx, assignment); err != nil {
			return err
		}
	}

	for _, dependency := range data.AssetDependencies {
		if tombItems[dependency.Id] {
			continue
		}
		if err = repository.SaveDependency(tx, dependency); err != nil {
			return err
		}
	}

	for _, dependency := range data.CollectionDependencies {
		if tombItems[dependency.Id] {
			continue
		}
		_, err = repository.GetCollectionDependency(tx, dependency.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrCollectionDependencyNotFound) {
				_, err = repository.AddCollectionDependency(
					tx, dependency.Id, dependency.AssetId, dependency.DependencyId, dependency.DependencyTypeId)
				if err != nil {
					if err.Error() == "UNIQUE constraint failed: collection_dependency.asset_id, collection_dependency.dependency_id" {
						continue
					}
					return err
				}
			} else {
				return err
			}
		}
	}

	for _, template := range data.Templates {
		if tombItems[template.Id] {
			continue
		}
		localTemplate, err := repository.GetTemplate(tx, template.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrTemplateNotFound) {
				_, err = repository.AddTemplate(
					tx, template.Id, template.Name, template.Extension, template.Chunks, template.XxhashChecksum, template.FileSize)
				if err != nil {
					return err
				}
				if err = setSyncTrashState(tx, "template", template.Id, template.Trashed, template.MTime); err != nil {
					return err
				}
			} else {
				return err
			}
		} else if localTemplate.MTime < template.MTime {
			if err = setSyncTrashState(tx, "template", template.Id, template.Trashed, template.MTime); err != nil {
				return err
			}
		}
	}

	for _, workflow := range data.Workflows {
		if tombItems[workflow.Id] {
			continue
		}
		localWorkflow, err := repository.GetWorkflow(tx, workflow.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrWorkflowNotFound) {
				_, err = repository.CreateWorkflow(
					tx, workflow.Id, workflow.Name, []models.WorkflowAsset{}, []models.WorkflowCollection{}, []models.WorkflowLink{})
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localWorkflow.MTime < workflow.MTime {
				err = repository.RenameWorkflow(tx, workflow.Id, workflow.Name)
				if err != nil {
					return err
				}
			}
		}
	}

	for _, workflowLink := range data.WorkflowLinks {
		if tombItems[workflowLink.Id] {
			continue
		}
		localWorkflowLink, err := repository.GetWorkflowLink(tx, workflowLink.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrWorkflowLinkNotFound) {
				err = repository.AddLinkWorkflow(tx, workflowLink.Id, workflowLink.Name, workflowLink.CollectionTypeId, workflowLink.WorkflowId, workflowLink.LinkedWorkflowId)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localWorkflowLink.MTime < workflowLink.MTime {
				err = repository.RenameLinkedWorkflow(tx, workflowLink.Id, workflowLink.Name)
				if err != nil {
					return err
				}
			}
		}
	}

	for _, workflowCollection := range data.WorkflowCollections {
		if tombItems[workflowCollection.Id] {
			continue
		}
		localWorkflowCollection, err := repository.GetWorkflowCollection(tx, workflowCollection.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrWorkflowCollectionNotFound) {
				_, err = repository.CreateWorkflowCollection(tx, workflowCollection.Id, workflowCollection.Name, workflowCollection.WorkflowId, workflowCollection.CollectionTypeId)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localWorkflowCollection.MTime < workflowCollection.MTime {
				_, err = repository.UpdateWorkflowCollection(
					tx, workflowCollection.Id, workflowCollection.Name, workflowCollection.CollectionTypeId)
				if err != nil {
					return err
				}
			}
		}

	}

	for _, workflowAsset := range data.WorkflowAssets {
		if tombItems[workflowAsset.Id] {
			continue
		}
		localWorkflowAsset, err := repository.GetWorkflowAsset(tx, workflowAsset.Id)
		if err != nil {
			if errors.Is(err, error_service.ErrWorkflowAssetNotFound) {
				_, err = repository.CreateWorkflowAsset(tx, workflowAsset.Id, workflowAsset.Name, workflowAsset.WorkflowId, workflowAsset.AssetTypeId, workflowAsset.IsResource, workflowAsset.TemplateId, workflowAsset.Pointer, workflowAsset.IsLink)
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			if localWorkflowAsset.MTime < workflowAsset.MTime {
				_, err = repository.UpdateWorkflowAsset(tx, workflowAsset.Id, workflowAsset.Name, workflowAsset.AssetTypeId, workflowAsset.IsResource, workflowAsset.TemplateId, workflowAsset.Pointer, workflowAsset.IsLink)
				if err != nil {
					return err
				}
			}
		}
	}

	for _, integrationProject := range data.IntegrationProjects {
		if tombItems[integrationProject.Id] {
			continue
		}
		localProject, err := repository.GetIntegrationProject(tx, integrationProject.Id)
		if err != nil {
			_, err = repository.CreateIntegrationProject(tx, integrationProject.IntegrationId, integrationProject.ExternalProjectId, integrationProject.ExternalProjectName, integrationProject.ApiUrl, integrationProject.SyncOptions, integrationProject.LinkedByUserId, integrationProject.LinkedAt, integrationProject.Enabled)
			if err != nil {
				return err
			}
		} else {
			if localProject.MTime < integrationProject.MTime {
				_, err = repository.UpdateIntegrationProject(tx, integrationProject.Id, integrationProject.ExternalProjectId, integrationProject.ExternalProjectName, integrationProject.ApiUrl, integrationProject.SyncOptions, integrationProject.Enabled)
				if err != nil {
					return err
				}
			}
		}
	}

	for _, mapping := range data.IntegrationCollectionMappings {
		if tombItems[mapping.Id] {
			continue
		}
		localMapping, err := repository.GetCollectionMapping(tx, mapping.Id)
		if err != nil {
			_, err = repository.CreateCollectionMapping(tx, mapping.IntegrationId, mapping.ExternalId, mapping.ExternalType, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalPath, mapping.ExternalMetadata, mapping.CollectionId, mapping.SyncedAt)
			if err != nil {
				return err
			}
		} else {
			if localMapping.MTime < mapping.MTime {
				_, err = repository.UpdateCollectionMapping(tx, mapping.Id, mapping.ExternalType, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalPath, mapping.ExternalMetadata, mapping.CollectionId, mapping.SyncedAt)
				if err != nil {
					return err
				}
			}
		}
	}

	for _, mapping := range data.IntegrationAssetMappings {
		if tombItems[mapping.Id] {
			continue
		}
		localMapping, err := repository.GetAssetMapping(tx, mapping.Id)
		if err != nil {
			_, err = repository.CreateAssetMapping(tx, mapping.IntegrationId, mapping.ExternalId, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalType, mapping.ExternalStatus, mapping.ExternalAssignees, mapping.ExternalMetadata, mapping.AssetId, mapping.LastPushedCheckpointId, mapping.SyncedAt)
			if err != nil {
				return err
			}
		} else {
			if localMapping.MTime < mapping.MTime {
				_, err = repository.UpdateAssetMapping(tx, mapping.Id, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalType, mapping.ExternalStatus, mapping.ExternalAssignees, mapping.ExternalMetadata, mapping.AssetId, mapping.LastPushedCheckpointId, mapping.SyncedAt)
				if err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func OverWriteProjectData(tx *sqlx.Tx, data ProjectData) error {
	if err := repository.ApplySyncableProjectConfigs(tx, data.ProjectConfigs); err != nil {
		return err
	}
	// Sort
	start := time.Now()
	sortedCollections, err := repository.TopologicalSort(data.Collections)
	if err != nil {
		return err
	}
	data.Collections = sortedCollections
	elapsed := time.Since(start)
	fmt.Printf("sort data took %s\n", elapsed)

	previewIds := []string{}
	if data.ProjectPreview != "" && !utils.Contains(previewIds, data.ProjectPreview) {
		previewIds = append(previewIds, data.ProjectPreview)
	}

	for _, asset := range data.Assets {
		if asset.PreviewId != "" && !utils.Contains(previewIds, asset.PreviewId) {
			previewIds = append(previewIds, asset.PreviewId)
		}
	}
	for _, collection := range data.Collections {
		if collection.PreviewId != "" && !utils.Contains(previewIds, collection.PreviewId) {
			previewIds = append(previewIds, collection.PreviewId)
		}
	}
	for _, assetCheckpoint := range data.AssetsCheckpoints {
		if assetCheckpoint.PreviewId != "" && !utils.Contains(previewIds, assetCheckpoint.PreviewId) {
			previewIds = append(previewIds, assetCheckpoint.PreviewId)
		}
	}

	missingPreviews, err := repository.GetNonExistingPreviews(tx, previewIds)
	if err != nil {
		return err
	}
	if len(missingPreviews) != 0 {
		return errors.New("data have missing previews")
	}

	if data.ProjectPreview != "" {
		_, err = tx.Exec(`
		INSERT INTO config (name, value, mtime, synced)
		VALUES ('project_preview', $1, $2, 1)
		ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, mtime = EXCLUDED.mtime, synced = 1
	`, data.ProjectPreview, utils.GetEpochTime())
		if err != nil {
			return err
		}
	}

	for _, role := range data.Roles {
		roleAttributes := models.RoleAttributes{
			ViewCollection:   role.ViewCollection,
			CreateCollection: role.CreateCollection,
			UpdateCollection: role.UpdateCollection,
			DeleteCollection: role.DeleteCollection,

			ViewAsset:   role.ViewAsset,
			CreateAsset: role.CreateAsset,
			UpdateAsset: role.UpdateAsset,
			DeleteAsset: role.DeleteAsset,

			ViewTemplate:   role.ViewTemplate,
			CreateTemplate: role.CreateTemplate,
			UpdateTemplate: role.UpdateTemplate,
			DeleteTemplate: role.DeleteTemplate,

			ViewCheckpoint:   role.ViewCheckpoint,
			CreateCheckpoint: role.CreateCheckpoint,
			DeleteCheckpoint: role.DeleteCheckpoint,

			PullChunk: role.PullChunk,

			AssignAsset:   role.AssignAsset,
			UnassignAsset: role.UnassignAsset,

			AddUser:    role.AddUser,
			RemoveUser: role.RemoveUser,
			ChangeRole: role.ChangeRole,

			ChangeStatus:   role.ChangeStatus,
			SetDoneAsset:   role.SetDoneAsset,
			SetRetakeAsset: role.SetRetakeAsset,

			ViewDoneAsset: role.ViewDoneAsset,

			ManageDependencies: role.ManageDependencies,
			ManageShareLinks:   role.ManageShareLinks,

			ManageCollectionTypes: role.ManageCollectionTypes,
			ManageAssetTypes:      role.ManageAssetTypes,
			ManageDependencyTypes: role.ManageDependencyTypes,
			ManageStatuses:        role.ManageStatuses,
			ManageTags:            role.ManageTags,
			ManageWorkflows:       role.ManageWorkflows,
			ManageIntegrations:    role.ManageIntegrations,
			ManageProjectSettings: role.ManageProjectSettings,
			ManageRoles:           role.ManageRoles,
			ProjectWideScope:      role.ProjectWideScope,
			PurgeTrash:            role.PurgeTrash,
		}
		_, err := repository.CreateRole(tx, role.Id, role.Name, roleAttributes)
		if err != nil {
			return err
		}
	}

	for _, user := range data.Users {
		_, err := repository.AddKnownUser(
			tx, user.Id, user.Email, user.Username,
			user.FirstName, user.LastName, user.RoleId, user.Photo, false)
		if err != nil {
			return err
		}
	}

	for _, collectionType := range data.CollectionTypes {
		_, err = repository.CreateCollectionType(
			tx, collectionType.Id, collectionType.Name, collectionType.Icon)
		if err != nil {
			return err
		}
	}

	for _, assetType := range data.AssetTypes {
		_, err = repository.CreateAssetType(
			tx, assetType.Id, assetType.Name, assetType.Icon)
		if err != nil {
			return err
		}
	}

	for _, dependencyType := range data.DependencyTypes {
		_, err = repository.CreateDependencyType(
			tx, dependencyType.Id, dependencyType.Name)
		if err != nil {
			return err
		}
	}

	for _, status := range data.Statuses {
		_, err = repository.CreateStatus(
			tx, status.Id, status.Name, status.ShortName, status.Color)
		if err != nil {
			return err
		}
	}

	for _, tag := range data.Tags {
		_, err = repository.CreateTag(tx, tag.Id, tag.Name)
		if err != nil {
			return err
		}
	}

	start = time.Now()
	for _, collection := range data.Collections {
		err = repository.AddCollection(
			tx, collection.Id, collection.Name, collection.Description, collection.CollectionTypeId, collection.ParentId, collection.PreviewId, collection.IsShared)
		if err != nil {
			if err.Error() == "parent collection not found" {
				continue
			}
			return err
		}
		if err = setSyncTrashState(tx, "collection", collection.Id, collection.Trashed, collection.MTime); err != nil {
			return err
		}
	}
	elapsed = time.Since(start)
	fmt.Printf("collection write took %s\n", elapsed)

	for _, collectionAssignee := range data.CollectionAssignees {
		err = repository.AddAssignee(
			tx, collectionAssignee.Id, collectionAssignee.CollectionId, collectionAssignee.AssigneeId)
		if err != nil {
			return err
		}
	}

	start = time.Now()
	localAssets, err := repository.GetSimpleAssets(tx)
	if err != nil {
		return err
	}
	localAssetsIndex := make(map[string]int)
	for i, t := range localAssets {
		localAssetsIndex[t.Id] = i
	}

	createAssetQuery := `
		INSERT INTO asset 
		(id, assignee_id, mtime, created_at, name, description, extension, asset_type_id, collection_id, is_resource, status_id, pointer, is_link, preview_id, trashed)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?);
	`
	createAssetStmt, err := tx.Prepare(createAssetQuery)
	if err != nil {
		return err
	}

	for _, asset := range data.Assets {
		_, err := createAssetStmt.Exec(asset.Id, asset.AssigneeId, asset.MTime, asset.CreatedAt, asset.Name, asset.Description, asset.Extension, asset.AssetTypeId, asset.CollectionId, asset.IsResource, asset.StatusId, asset.Pointer, asset.IsLink, asset.PreviewId, asset.Trashed)
		if err != nil {
			return err
		}
	}
	elapsed = time.Since(start)
	fmt.Printf("asset write took %s\n", elapsed)

	start = time.Now()
	if err = repository.SaveCheckpoints(tx, data.AssetsCheckpoints, false); err != nil {
		return err
	}
	elapsed = time.Since(start)
	fmt.Printf("checkpoint write took %s\n", elapsed)

	for _, assetTag := range data.AssetsTags {
		err = repository.AddTagToAssetById(tx, assetTag.Id, assetTag.AssetId, assetTag.TagId)
		if err != nil {
			if err.Error() == "UNIQUE constraint failed: asset_tag.asset_id, asset_tag.tag_id" {
				continue
			}
			return err
		}
	}

	for _, assignment := range data.AssetCheckpointTags {
		if err = repository.SaveAssetCheckpointTag(tx, assignment); err != nil {
			return err
		}
	}

	for _, dependency := range data.AssetDependencies {
		if err = repository.SaveDependency(tx, dependency); err != nil {
			return err
		}
	}

	for _, dependency := range data.CollectionDependencies {
		_, err = repository.AddCollectionDependency(
			tx, dependency.Id, dependency.AssetId, dependency.DependencyId, dependency.DependencyTypeId)
		if err != nil {
			if err.Error() == "UNIQUE constraint failed: collection_dependency.asset_id, collection_dependency.dependency_id" {
				continue
			}
			return err
		}
	}

	for _, template := range data.Templates {
		_, err = repository.AddTemplate(
			tx, template.Id, template.Name, template.Extension, template.Chunks, template.XxhashChecksum, template.FileSize)
		if err != nil {
			return err
		}
		if err = setSyncTrashState(tx, "template", template.Id, template.Trashed, template.MTime); err != nil {
			return err
		}
	}

	for _, workflow := range data.Workflows {
		_, err = repository.CreateWorkflow(
			tx, workflow.Id, workflow.Name, []models.WorkflowAsset{}, []models.WorkflowCollection{}, []models.WorkflowLink{})
		if err != nil {
			return err
		}
	}

	for _, workflowLink := range data.WorkflowLinks {
		err = repository.AddLinkWorkflow(tx, workflowLink.Id, workflowLink.Name, workflowLink.CollectionTypeId, workflowLink.WorkflowId, workflowLink.LinkedWorkflowId)
		if err != nil {
			return err
		}
	}

	for _, workflowCollection := range data.WorkflowCollections {
		_, err = repository.CreateWorkflowCollection(tx, workflowCollection.Id, workflowCollection.Name, workflowCollection.WorkflowId, workflowCollection.CollectionTypeId)
		if err != nil {
			return err
		}
	}

	for _, workflowAsset := range data.WorkflowAssets {
		_, err = repository.CreateWorkflowAsset(tx, workflowAsset.Id, workflowAsset.Name, workflowAsset.WorkflowId, workflowAsset.AssetTypeId, workflowAsset.IsResource, workflowAsset.TemplateId, workflowAsset.Pointer, workflowAsset.IsLink)
		if err != nil {
			return err
		}
	}

	for _, integrationProject := range data.IntegrationProjects {
		_, err = repository.CreateIntegrationProject(tx, integrationProject.IntegrationId, integrationProject.ExternalProjectId, integrationProject.ExternalProjectName, integrationProject.ApiUrl, integrationProject.SyncOptions, integrationProject.LinkedByUserId, integrationProject.LinkedAt, integrationProject.Enabled)
		if err != nil {
			return err
		}
	}

	for _, mapping := range data.IntegrationCollectionMappings {
		_, err = repository.CreateCollectionMapping(tx, mapping.IntegrationId, mapping.ExternalId, mapping.ExternalType, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalPath, mapping.ExternalMetadata, mapping.CollectionId, mapping.SyncedAt)
		if err != nil {
			return err
		}
	}

	for _, mapping := range data.IntegrationAssetMappings {
		_, err = repository.CreateAssetMapping(tx, mapping.IntegrationId, mapping.ExternalId, mapping.ExternalName, mapping.ExternalParentId, mapping.ExternalType, mapping.ExternalStatus, mapping.ExternalAssignees, mapping.ExternalMetadata, mapping.AssetId, mapping.LastPushedCheckpointId, mapping.SyncedAt)
		if err != nil {
			return err
		}
	}

	return nil
}

func FetchData(remoteUrl string, userId string) (ProjectData, error) {
	userData := ProjectData{}
	userDataPb := repositorypb.ProjectData{}
	if utils.IsValidURL(remoteUrl) {
		type userTokenStruct struct {
			UserId string `json:"user_id"`
		}
		dataUrl := remoteUrl + "/data"

		userToken := userTokenStruct{
			UserId: userId,
		}
		jsonData, err := json.Marshal(userToken)
		if err != nil {
			return userData, err
		}

		req, err := http.NewRequest("GET", dataUrl, bytes.NewBuffer(jsonData))
		if err != nil {
			return userData, err
		}
		req.Header.Set("Clustta-Agent", constants.USER_AGENT)

		client := &http.Client{}
		response, err := client.Do(req)
		if err != nil {
			return userData, err
		}
		defer response.Body.Close()

		responseCode := response.StatusCode
		if responseCode == 200 {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return userData, fmt.Errorf("error reading response body: %s", err.Error())
			}

			decompressedData, err := zstd.Decompress(nil, body)
			if err != nil {
				return userData, err
			}

			err = proto.Unmarshal(decompressedData, &userDataPb)
			if err != nil {
				return userData, err
			}

			userData = ProjectData{
				ProjectPreview:      userDataPb.ProjectPreview,
				ProjectConfigs:      repository.FromPbProjectConfigs(userDataPb.ProjectConfigs),
				CollectionTypes:     repository.FromPbCollectionTypes(userDataPb.CollectionTypes),
				Collections:         repository.FromPbCollections(userDataPb.Collections),
				CollectionAssignees: repository.FromPbCollectionAssignees(userDataPb.CollectionAssignees),

				AssetTypes:             repository.FromPbAssetTypes(userDataPb.AssetTypes),
				Assets:                 repository.FromPbAssets(userDataPb.Assets),
				AssetsCheckpoints:      repository.FromPbCheckpoints(userDataPb.AssetsCheckpoints),
				AssetCheckpointTags:    repository.FromPbAssetCheckpointTags(userDataPb.AssetCheckpointTags),
				AssetDependencies:      repository.FromPbAssetDependencies(userDataPb.AssetDependencies),
				CollectionDependencies: repository.FromPbCollectionDependencies(userDataPb.CollectionDependencies),

				Statuses:        repository.FromPbStatuses(userDataPb.Statuses),
				DependencyTypes: repository.FromPbDependencyTypes(userDataPb.DependencyTypes),

				Users: repository.FromPbUsers(userDataPb.Users),
				Roles: repository.FromPbRoles(userDataPb.Roles),

				Templates: repository.FromPbTemplates(userDataPb.Templates),

				Workflows:           repository.FromPbWorkflows(userDataPb.Workflows),
				WorkflowLinks:       repository.FromPbWorkflowLinks(userDataPb.WorkflowLinks),
				WorkflowCollections: repository.FromPbWorkflowCollections(userDataPb.WorkflowCollections),
				WorkflowAssets:      repository.FromPbWorkflowAssets(userDataPb.WorkflowAssets),

				Tags:       repository.FromPbTags(userDataPb.Tags),
				AssetsTags: repository.FromPbAssetTags(userDataPb.AssetsTags),

				IntegrationProjects:           repository.FromPbIntegrationProjects(userDataPb.IntegrationProjects),
				IntegrationCollectionMappings: repository.FromPbIntegrationCollectionMappings(userDataPb.IntegrationCollectionMappings),
				IntegrationAssetMappings:      repository.FromPbIntegrationAssetMappings(userDataPb.IntegrationAssetMappings),
			}

			return userData, nil
		} else if responseCode == 400 {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return userData, err
			}
			return userData, errors.New(string(body))
		}
		body, err := io.ReadAll(response.Body)
		if err != nil {
			return userData, err
		}
		return userData, fmt.Errorf("unknown error while fetching data. url: %s, status code: %d, message: %s", dataUrl, responseCode, string(body))
	} else if utils.FileExists(remoteUrl) {
		db, err := utils.OpenDb(remoteUrl)
		if err != nil {
			return userData, err
		}
		defer db.Close()
		remoteTx, err := db.Beginx()
		if err != nil {
			return userData, err
		}
		defer remoteTx.Rollback()
		userData, err = LoadUserData(remoteTx, userId)
		if err != nil {
			return userData, err
		}
	} else {
		return userData, fmt.Errorf("invalid url:%s", remoteUrl)
	}
	return userData, nil

}

func CalculateMissingPreviews(tx *sqlx.Tx, data ProjectData) ([]string, error) {
	previewIds := []string{}
	if data.ProjectPreview != "" && !utils.Contains(previewIds, data.ProjectPreview) {
		previewIds = append(previewIds, data.ProjectPreview)
	}

	for _, asset := range data.Assets {
		if asset.PreviewId != "" && !utils.Contains(previewIds, asset.PreviewId) {
			previewIds = append(previewIds, asset.PreviewId)
		}
	}
	for _, collection := range data.Collections {
		if collection.PreviewId != "" && !utils.Contains(previewIds, collection.PreviewId) {
			previewIds = append(previewIds, collection.PreviewId)
		}
	}
	for _, assetCheckpoint := range data.AssetsCheckpoints {
		if assetCheckpoint.PreviewId != "" && !utils.Contains(previewIds, assetCheckpoint.PreviewId) {
			previewIds = append(previewIds, assetCheckpoint.PreviewId)
		}
	}

	missingPreviews, err := repository.GetNonExistingPreviews(tx, previewIds)
	return missingPreviews, err
}

func CalculateMissingChunks(tx *sqlx.Tx, data ProjectData, userId string, syncOptions SyncOptions) ([]string, []string, int, error) {
	assetsIds := []string{}

	for _, asset := range data.Assets {
		if asset.AssigneeId == userId {
			assetsIds = append(assetsIds, asset.Id)
		} else if syncOptions.AssetDependencies && asset.IsDependency {
			assetsIds = append(assetsIds, asset.Id)
		} else if syncOptions.Assets {
			assetsIds = append(assetsIds, asset.Id)
		}
	}

	// Maps to keep track of the latest checkpoint for each collection
	latestAssetCheckpoints := make(map[string]models.Checkpoint)
	// Iterate over asset checkpoints to find the latest for each collection
	for _, assetCheckpoint := range data.AssetsCheckpoints {
		if utils.Contains(assetsIds, assetCheckpoint.AssetId) {
			existingCheckpoint, found := latestAssetCheckpoints[assetCheckpoint.AssetId]
			if !found || assetCheckpoint.CreatedAt > existingCheckpoint.CreatedAt {
				latestAssetCheckpoints[assetCheckpoint.AssetId] = assetCheckpoint
			}
		}
	}

	// Now gather all the chunks from the latest checkpoints
	// chunks := []string{}
	seenChunks := make(map[string]bool)
	missingChunks := []string{}
	allChunks := []string{}
	totalSize := 0
	for _, checkpoint := range latestAssetCheckpoints {
		chunkHashes := strings.Split(checkpoint.Chunks, ",")
		checkpointFullyDownloaded := true
		for _, chunkHash := range chunkHashes {
			if chunk_service.ChunkExists(chunkHash, tx, seenChunks) {
				continue
			}
			if !utils.Contains(missingChunks, chunkHash) {
				checkpointFullyDownloaded = false
				missingChunks = append(missingChunks, chunkHash)
			}
		}
		if !checkpointFullyDownloaded {
			totalSize += checkpoint.FileSize
			allChunks = append(allChunks, chunkHashes...)
		}
	}

	for _, template := range data.Templates {
		chunkHashes := strings.Split(template.Chunks, ",")
		templateFullyDownloaded := true
		for _, chunkHash := range chunkHashes {
			if chunk_service.ChunkExists(chunkHash, tx, seenChunks) {
				continue
			}
			if !utils.Contains(missingChunks, chunkHash) {
				templateFullyDownloaded = false
				missingChunks = append(missingChunks, chunkHash)
			}
		}
		if !templateFullyDownloaded {
			totalSize += template.FileSize
			allChunks = append(allChunks, chunkHashes...)
		}
	}

	return missingChunks, allChunks, totalSize, nil
}
func CalculateCheckpointsMissingChunks(tx *sqlx.Tx, checkpoints []models.Checkpoint) ([]string, []string, int, error) {
	// Now gather all the chunks from the latest checkpoints
	// chunks := []string{}
	seenChunks := make(map[string]bool)
	missingChunks := []string{}
	allChunks := []string{}
	totalSize := 0
	for _, checkpoint := range checkpoints {
		chunkHashes := strings.Split(checkpoint.Chunks, ",")
		checkpointFullyDownloaded := true
		for _, chunkHash := range chunkHashes {
			if chunk_service.ChunkExists(chunkHash, tx, seenChunks) {
				continue
			}
			if !utils.Contains(missingChunks, chunkHash) {
				checkpointFullyDownloaded = false
				missingChunks = append(missingChunks, chunkHash)
			}
		}
		if !checkpointFullyDownloaded {
			totalSize += checkpoint.FileSize
			allChunks = append(allChunks, chunkHashes...)
		}
	}

	return missingChunks, allChunks, totalSize, nil
}

func DownloadCheckpoint(ctx context.Context, projectPath, remoteUrl string, checkpointId string, userId string, callback func(int, int, string, string)) error {
	dbConn, err := utils.OpenDb(projectPath)
	if err != nil {
		return err
	}
	defer dbConn.Close()
	tx, err := dbConn.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	checkpoint, err := repository.GetCheckpoint(tx, checkpointId)
	if err != nil {
		return err
	}
	missingChunks, allChunks, totalSize, err := CalculateCheckpointsMissingChunks(tx, []models.Checkpoint{checkpoint})
	if err != nil {
		return err
	}
	tx.Rollback()

	if len(missingChunks) > 0 {
		err = chunk_service.PullStreamChunks(ctx, projectPath, remoteUrl, missingChunks, allChunks, totalSize, callback)
		if err != nil {
			return err
		}
	}
	return nil
}

func DownloadCheckpoints(ctx context.Context, projectPath, remoteUrl string, checkpointIds []string, userId string, callback func(int, int, string, string)) error {
	dbConn, err := utils.OpenDb(projectPath)
	if err != nil {
		return err
	}
	defer dbConn.Close()
	tx, err := dbConn.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	quotedcheckpointIds := make([]string, len(checkpointIds))
	for i, id := range checkpointIds {
		quotedcheckpointIds[i] = fmt.Sprintf("\"%s\"", id)
	}

	checkpoints := []models.Checkpoint{}
	err = tx.Select(&checkpoints, fmt.Sprintf("SELECT * FROM asset_checkpoint WHERE id IN (%s)", strings.Join(quotedcheckpointIds, ",")))
	if err != nil {
		return err
	}
	missingChunks, allChunks, totalSize, err := CalculateCheckpointsMissingChunks(tx, checkpoints)
	if err != nil {
		return err
	}
	tx.Rollback()

	if len(missingChunks) > 0 {
		err = chunk_service.PullStreamChunks(ctx, projectPath, remoteUrl, missingChunks, allChunks, totalSize, callback)
		if err != nil {
			return err
		}
	}
	return nil
}

func SyncData(workingData, remoteUrl string, user auth_service.User) error {
	dbConn, err := utils.OpenDb(workingData)
	if err != nil {
		return err
	}
	defer dbConn.Close()
	tx, err := dbConn.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	data, err := FetchData(remoteUrl, user.Id)
	if err != nil {
		return err
	}
	println("recieve")
	err = ClearLocalData(tx)
	if err != nil {
		return err
	}
	err = WriteProjectData(tx, data, false)
	if err != nil {
		return err
	}
	err = tx.Commit()
	if err != nil {
		return err
	}
	return nil
}

func IsUnsynced(tx *sqlx.Tx) (bool, error) {
	data, err := LoadChangedData(tx)
	if err != nil {
		return false, err
	}
	if data.IsEmpty() {
		return false, nil
	}
	return true, nil
}

func FetchChunksInfo(remoteUrl string, userId string, chunks []string) ([]chunk_service.ChunkInfo, error) {
	if utils.IsValidURL(remoteUrl) {

		dataUrl := remoteUrl + "/chunks-info"

		jsonData, err := json.Marshal(chunks)
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}

		req, err := http.NewRequest("GET", dataUrl, bytes.NewBuffer(jsonData))
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}
		req.Header.Set("Clustta-Agent", constants.USER_AGENT)

		client := &http.Client{}
		response, err := client.Do(req)
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}
		defer response.Body.Close()

		responseCode := response.StatusCode
		responseData := []chunk_service.ChunkInfo{}
		if responseCode == 200 {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []chunk_service.ChunkInfo{}, fmt.Errorf("error reading response body: %s", err.Error())
			}
			err = json.Unmarshal(body, &responseData)
			if err != nil {
				return []chunk_service.ChunkInfo{}, err
			}
			return responseData, nil
		} else {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []chunk_service.ChunkInfo{}, err
			}
			println(string(body))
			return []chunk_service.ChunkInfo{}, errors.New(string(body))
		}
	} else if utils.FileExists(remoteUrl) {
		dbConn, err := utils.OpenDb(remoteUrl)
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}
		defer dbConn.Close()
		remoteTx, err := dbConn.Beginx()
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}
		defer remoteTx.Rollback()

		ChunksInfo, err := chunk_service.GetChunksInfo(remoteTx, chunks)
		if err != nil {
			return []chunk_service.ChunkInfo{}, err
		}
		return ChunksInfo, nil
	} else {
		return []chunk_service.ChunkInfo{}, fmt.Errorf("invalid url:%s", remoteUrl)
	}
}

func FetchMissingChunks(remoteUrl string, userId string, chunks []string) ([]string, error) {
	if utils.IsValidURL(remoteUrl) {

		dataUrl := remoteUrl + "/chunks-missing"

		jsonData, err := json.Marshal(chunks)
		if err != nil {
			return []string{}, err
		}

		req, err := http.NewRequest("GET", dataUrl, bytes.NewBuffer(jsonData))
		if err != nil {
			return []string{}, err
		}
		req.Header.Set("Clustta-Agent", constants.USER_AGENT)

		client := &http.Client{}
		response, err := client.Do(req)
		if err != nil {
			return []string{}, err
		}
		defer response.Body.Close()

		responseCode := response.StatusCode
		responseData := []string{}
		if responseCode == 200 {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []string{}, fmt.Errorf("error reading response body: %s", err.Error())
			}
			err = json.Unmarshal(body, &responseData)
			if err != nil {
				return []string{}, err
			}
			return responseData, nil
		} else {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []string{}, err
			}
			return []string{}, errors.New(string(body))
		}
	} else if utils.FileExists(remoteUrl) {
		dbConn, err := utils.OpenDb(remoteUrl)
		if err != nil {
			return []string{}, err
		}
		defer dbConn.Close()
		remoteTx, err := dbConn.Beginx()
		if err != nil {
			return []string{}, err
		}
		defer remoteTx.Rollback()

		missingChunks := []string{}
		seenChunks := make(map[string]bool)
		for _, chunkHash := range chunks {
			if chunk_service.ChunkExists(chunkHash, remoteTx, seenChunks) {
				continue
			}
			missingChunks = append(missingChunks, chunkHash)
		}
		return missingChunks, nil
	} else {
		return []string{}, fmt.Errorf("invalid url:%s", remoteUrl)
	}
}

func FetchMissingPreviews(remoteUrl string, userId string, previews []string) ([]string, error) {
	if utils.IsValidURL(remoteUrl) {

		dataUrl := remoteUrl + "/previews-exist"

		jsonData, err := json.Marshal(previews)
		if err != nil {
			return []string{}, err
		}

		req, err := http.NewRequest("GET", dataUrl, bytes.NewBuffer(jsonData))
		if err != nil {
			return []string{}, err
		}
		req.Header.Set("Clustta-Agent", constants.USER_AGENT)

		client := &http.Client{}
		response, err := client.Do(req)
		if err != nil {
			return []string{}, err
		}
		defer response.Body.Close()

		responseCode := response.StatusCode
		responseData := []string{}
		if responseCode == 200 {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []string{}, fmt.Errorf("error reading response body: %s", err.Error())
			}
			err = json.Unmarshal(body, &responseData)
			if err != nil {
				return []string{}, err
			}
			return responseData, nil
		} else {
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return []string{}, err
			}
			return []string{}, errors.New(string(body))
		}
	} else if utils.FileExists(remoteUrl) {
		dbConn, err := utils.OpenDb(remoteUrl)
		if err != nil {
			return []string{}, err
		}
		defer dbConn.Close()
		remoteTx, err := dbConn.Beginx()
		if err != nil {
			return []string{}, err
		}
		defer remoteTx.Rollback()

		missingPreviews := []string{}
		for _, previewHash := range previews {
			if repository.PreviewExists(previewHash, remoteTx) {
				continue
			}
			missingPreviews = append(missingPreviews, previewHash)
		}
		return missingPreviews, nil
	} else {
		return []string{}, fmt.Errorf("invalid url:%s", remoteUrl)
	}
}
