package main

import (
	"clustta/internal/metadata_service"
	"clustta/internal/repository"
	"clustta/internal/utils"
	"encoding/json"
	"errors"
	"fmt"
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
	out, e := metadata_service.ApplyAssets(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after asset patch (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)

	if ddb, dErr := openStudioDashboardDB(); dErr == nil {
		projectName := r.PathValue("project")
		var actor struct {
			FirstName string `db:"first_name"`
			LastName  string `db:"last_name"`
			UserName  string `db:"username"`
		}
		_ = ddb.Get(&actor, `SELECT first_name, last_name, username FROM "user" WHERE id = $1`, id)
		actorName := formatStudioActorName(actor.FirstName, actor.LastName, actor.UserName)
		if readTx, txErr := db.Beginx(); txErr == nil {
			for _, patch := range req.Assets {
				if asset, getErr := repository.GetAsset(readTx, patch.Id); getErr == nil {
					var assignees []string
					if asset.AssigneeId != "" {
						assignees = []string{asset.AssigneeId}
					}
					dispatchStudioAssetEvent(ddb, projectName, asset.Id, asset.Name, "", id, actorName, fmt.Sprintf("updated %s", asset.Name), "asset.updated", assignees)
				}
			}
			_ = readTx.Rollback()
		}
		_ = ddb.Close()
	}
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
	out, e := metadata_service.ApplyCollections(tx, id, req)
	if e != nil {
		writeMutationError(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "Internal server error", 500)
		return
	}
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
	if idxErr := syncStudioProjectIndexFromFile(projectPath); idxErr != nil {
		log.Printf("Warning: Failed to update project registry after collection type update (%s): %v", projectPath, idxErr)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
