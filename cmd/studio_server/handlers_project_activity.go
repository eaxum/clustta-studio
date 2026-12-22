package main

import (
	"clustta/internal/projectactivity"
	"clustta/internal/repository"
	"clustta/internal/repository/replica"
	"clustta/internal/utils"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

func GetProjectActivity(w http.ResponseWriter, r *http.Request) {
	binding, ok := resolveReplica(w, r)
	if !ok {
		return
	}
	db, err := binding.open()
	if err != nil {
		replicaFailure(w, err)
		return
	}
	defer db.Close()
	tx, err := db.BeginTxx(r.Context(), nil)
	if err != nil {
		replicaFailure(w, err)
		return
	}
	defer tx.Rollback()
	user, err := repository.GetUser(tx, binding.subject)
	if err != nil {
		writeSnapshotError(w, err)
		return
	}
	projectID, err := utils.GetProjectId(tx)
	if err != nil {
		replicaFailure(w, err)
		return
	}
	scope := projectactivity.Scope{Subject: binding.subject, ProjectID: projectID, Admin: user.Role.Name == "admin", ViewCheckpoint: user.Role.ViewCheckpoint}
	if !scope.Admin {
		scope.Assets, scope.Collections, err = replica.ActivityVisibility(r.Context(), tx, binding.subject, user.Role)
		if err != nil {
			replicaFailure(w, err)
			return
		}
		subscribed := []string{}
		dashboard, err := openStudioDashboardDB()
		if err != nil {
			replicaFailure(w, err)
			return
		}
		defer dashboard.Close()
		if err := ensureStudioDashboardTables(dashboard); err != nil {
			replicaFailure(w, err)
			return
		}
		if err := dashboard.Select(&subscribed, `
			SELECT sub.asset_id FROM asset_subscription sub
			WHERE sub.user_id=$2 AND sub.muted=FALSE
			  AND (sub.project_id=$1 OR (sub.project_id=$3 AND NOT EXISTS (
			    SELECT 1 FROM asset_subscription canonical
			    WHERE canonical.project_id=$1 AND canonical.user_id=sub.user_id AND canonical.asset_id=sub.asset_id
			  )))
			ORDER BY sub.asset_id`, projectID, binding.subject, r.PathValue("project")); err != nil {
			replicaFailure(w, err)
			return
		}
		raw, err := json.Marshal(subscribed)
		if err != nil {
			replicaFailure(w, err)
			return
		}
		scope.Subscriptions = string(raw)
	}
	values := r.URL.Query()
	limit, _ := strconv.Atoi(values.Get("limit"))
	page, err := projectactivity.Read(tx, scope, projectactivity.Query{Mode: values.Get("mode"), Actor: values.Get("actor"), Search: values.Get("search"), Cursor: values.Get("cursor"), Limit: limit})
	if errors.Is(err, projectactivity.ErrCursor) {
		http.Error(w, "activity cursor outdated", http.StatusConflict)
		return
	}
	if err != nil {
		replicaFailure(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		replicaFailure(w, err)
		return
	}
	if !binding.current(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(page)
}
