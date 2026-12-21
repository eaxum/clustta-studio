package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"clustta/internal/chunk_service"
	"clustta/internal/repository"
	"clustta/internal/syncevents"
	"clustta/internal/utils"
)

const (
	sseKeepaliveInterval  = 15 * time.Second
	sseRevalidateInterval = 30 * time.Second
	sseWriteDeadline      = 30 * time.Second
)

func notifyProjectSyncEvent(projectPath string) {
	if projectID := readProjectIDShort(projectPath); projectID != "" {
		syncevents.Notify(projectID)
		return
	}
	syncevents.Notify(projectPath)
}

func readProjectIDShort(projectPath string) string {
	if !utils.FileExists(projectPath) {
		return ""
	}
	db, err := utils.OpenDb(projectPath)
	if err != nil {
		return ""
	}
	defer db.Close()
	tx, err := db.Beginx()
	if err != nil {
		return ""
	}
	defer tx.Rollback()
	id, err := utils.GetProjectId(tx)
	if err != nil {
		return ""
	}
	return id
}

func readStudioSyncTokenShort(projectPath, userID string) (string, string, int, bool) {
	if _, active, err := getStudioUser(userID); err != nil || !active {
		return "", "", http.StatusForbidden, false
	}
	if chunk_service.ProjectConversionActive(projectPath) {
		return "", "", http.StatusServiceUnavailable, false
	}
	unlock := chunk_service.LockProjectRequest(projectPath)
	defer unlock()

	if !utils.FileExists(projectPath) {
		return "", "", http.StatusNotFound, false
	}
	db, err := utils.OpenDb(projectPath)
	if err != nil {
		return "", "", http.StatusInternalServerError, false
	}
	defer db.Close()
	tx, err := db.Beginx()
	if err != nil {
		return "", "", http.StatusInternalServerError, false
	}
	defer tx.Rollback()
	if _, err := repository.GetUser(tx, userID); err != nil {
		return "", "", http.StatusForbidden, false
	}
	projectID, err := utils.GetProjectId(tx)
	if err != nil {
		return "", "", http.StatusInternalServerError, false
	}
	token, err := utils.GetProjectSyncToken(tx)
	if err != nil {
		return "", "", http.StatusInternalServerError, false
	}
	return projectID, token, http.StatusOK, true
}

// GetSyncEventsHandler streams SSE sync-token updates for a private Studio project
// without holding ProjectStorageMiddleware's request lock across the stream lifetime.
func GetSyncEventsHandler(w http.ResponseWriter, r *http.Request) {
	user, ok := authenticatedRepositoryUser(w, r)
	if !ok {
		return
	}
	projectPath, err := safeProjectPath(CONFIG.ProjectsDir, r.PathValue("project"))
	if err != nil {
		SendErrorResponse(w, "Invalid project name", http.StatusBadRequest)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		SendErrorResponse(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	controller := http.NewResponseController(w)

	// Subscribe by immutable project_id before reading the initial token.
	initialKey := readProjectIDShort(projectPath)
	if initialKey == "" {
		initialKey = projectPath
	}
	updates, unsubscribe := syncevents.Subscribe(initialKey)
	defer unsubscribe()

	_, initialToken, status, ok := readStudioSyncTokenShort(projectPath, user.Id)
	if !ok {
		SendErrorResponse(w, "Access denied", status)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	lastToken := initialToken
	if err := writeSSETokenEvent(w, flusher, controller, initialToken); err != nil {
		return
	}

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()
	revalidate := time.NewTicker(sseRevalidateInterval)
	defer revalidate.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			_, token, _, allowed := readStudioSyncTokenShort(projectPath, user.Id)
			if !allowed {
				return
			}
			if token != lastToken {
				lastToken = token
				if err := writeSSETokenEvent(w, flusher, controller, token); err != nil {
					return
				}
			}
		case <-revalidate.C:
			_, token, _, allowed := readStudioSyncTokenShort(projectPath, user.Id)
			if !allowed {
				return
			}
			if token != lastToken {
				lastToken = token
				if err := writeSSETokenEvent(w, flusher, controller, token); err != nil {
					return
				}
			}
		case <-keepalive.C:
			if err := controller.SetWriteDeadline(time.Now().Add(sseWriteDeadline)); err != nil {
				return
			}
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSETokenEvent(w http.ResponseWriter, flusher http.Flusher, controller *http.ResponseController, token string) error {
	payload, err := json.Marshal(map[string]string{"sync_token": token})
	if err != nil {
		return err
	}
	if err := controller.SetWriteDeadline(time.Now().Add(sseWriteDeadline)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: sync-token\ndata: %s\n\n", payload); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}
