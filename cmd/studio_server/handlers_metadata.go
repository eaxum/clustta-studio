package main

import (
	"clustta/internal/metadata_service"
	"clustta/internal/projectactivity"
	"clustta/internal/utils"
	"encoding/json"
	"errors"
	"github.com/jmoiron/sqlx"
	"log"
	"net/http"
)

func writeMutationError(w http.ResponseWriter, e error) {
	status := http.StatusUnprocessableEntity
	if errors.Is(e, metadata_service.ErrForbidden) {
		status = http.StatusForbidden
	}
	http.Error(w, e.Error(), status)
}
func openMutationProject(w http.ResponseWriter, r *http.Request) (string, string, *sqlx.DB, bool) {
	u, ok := getAuthUser(r)
	if !ok {
		http.Error(w, "Unauthorized", 401)
		return "", "", nil, false
	}
	path, e := safeProjectPath(CONFIG.ProjectsDir, r.PathValue("project"))
	if e != nil {
		http.Error(w, "Invalid project name", 400)
		return "", "", nil, false
	}
	if !utils.FileExists(path) {
		http.Error(w, "Project Not Found", 404)
		return "", "", nil, false
	}
	db, e := utils.OpenDb(path)
	if e != nil {
		http.Error(w, "Error opening project file", 500)
		return "", "", nil, false
	}
	return u.Id, path, db, true
}
func PatchAssetsHandler(w http.ResponseWriter, r *http.Request) {
	id, projectPath, db, ok := openMutationProject(w, r)
	if !ok {
		return
	}
	defer db.Close()
	var req metadata_service.AssetRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	tx, e := db.Beginx()
	if e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	defer tx.Rollback()
	activityBefore := metadata_service.CaptureAssetPatchActivity(tx, req)
	out, e := metadata_service.ApplyAssets(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	activityEvents, activityErr := metadata_service.RecordActivity(tx, id, "", activityBefore)
	if activityErr != nil {
		http.Error(w, "Failed to record project activity", http.StatusInternalServerError)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	notifyProjectSyncEvent(projectPath)
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after asset patch (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)

	metadata_service.DispatchCommittedMutation(metadata_service.CommittedMutation{
		ProjectID: r.PathValue("project"),
		ActorID:   id,
		Source:    metadata_service.MutationSourcePatch,
		Events:    activityEvents,
	})
}
func PatchCollectionsHandler(w http.ResponseWriter, r *http.Request) {
	id, projectPath, db, ok := openMutationProject(w, r)
	if !ok {
		return
	}
	defer db.Close()
	var req metadata_service.CollectionRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	tx, e := db.Beginx()
	if e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	defer tx.Rollback()
	ids := make([]string, 0, len(req.Collections))
	for _, patch := range req.Collections {
		ids = append(ids, patch.Id)
	}
	collectionActivity, e := projectactivity.CaptureCollections(tx, ids)
	if e != nil {
		http.Error(w, "Failed to capture collection activity", http.StatusInternalServerError)
		return
	}
	out, e := metadata_service.ApplyCollections(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	if e = collectionActivity.Record(tx, id, ""); e != nil {
		http.Error(w, "Failed to record collection activity", http.StatusInternalServerError)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	notifyProjectSyncEvent(projectPath)
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after collection patch (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func PutAssetTypeHandler(w http.ResponseWriter, r *http.Request) {
	id, projectPath, db, ok := openMutationProject(w, r)
	if !ok {
		return
	}
	defer db.Close()
	var req metadata_service.TypePutRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	req.Id = r.PathValue("type_id")
	tx, e := db.Beginx()
	if e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	defer tx.Rollback()
	out, e := metadata_service.PutAssetType(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	notifyProjectSyncEvent(projectPath)
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after asset type update (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func PutCollectionTypeHandler(w http.ResponseWriter, r *http.Request) {
	id, projectPath, db, ok := openMutationProject(w, r)
	if !ok {
		return
	}
	defer db.Close()
	var req metadata_service.TypePutRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	req.Id = r.PathValue("type_id")
	tx, e := db.Beginx()
	if e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	defer tx.Rollback()
	out, e := metadata_service.PutCollectionType(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	notifyProjectSyncEvent(projectPath)
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after collection type update (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
