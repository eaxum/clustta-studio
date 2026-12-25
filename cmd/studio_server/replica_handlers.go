package main

import (
	"clustta/internal/compatibility"
	"clustta/internal/error_service"
	"clustta/internal/metadata_service"
	"clustta/internal/repository"
	"clustta/internal/repository/replica"
	pb "clustta/internal/repository/repositorypb"
	"clustta/internal/utils"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/DataDog/zstd"
	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
)

func GetReplicaChanges(w http.ResponseWriter, r *http.Request) {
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
	if !requireReplicaMember(w, tx, binding.subject) {
		return
	}
	resp, err := replica.Changes(
		r.Context(),
		tx,
		binding.id,
		binding.subject,
		r.URL.Query().Get("cursor"),
	)
	if err != nil {
		writeSnapshotError(w, err)
		return
	}
	if err = tx.Commit(); err != nil {
		replicaFailure(w, err)
		return
	}
	data, err := encodeReplica(resp)
	if err != nil {
		replicaFailure(w, err)
		return
	}
	if !binding.current(w, r) {
		return
	}
	writeReplica(w, data)
}

func PostReplicaPublish(w http.ResponseWriter, r *http.Request) {
	binding, ok := resolveReplica(w, r)
	if !ok {
		return
	}
	if binding.readOnly {
		SendErrorResponse(w, "forbidden", http.StatusForbidden)
		return
	}
	req, err := decodePublishRequest(r)
	if err != nil {
		SendErrorResponse(w, err.Error(), http.StatusBadRequest)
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
	if !requireReplicaMember(w, tx, binding.subject) {
		return
	}
	activityBefore := metadata_service.CapturePublishActivity(tx, req.Rows, req.Deletions)
	receipt, err := replica.Publish(
		r.Context(),
		tx,
		binding.id,
		binding.subject,
		compatibility.FromContext(r.Context()).Version,
		false,
		req,
	)
	if err != nil {
		writePublishError(w, err)
		return
	}
	activityEvents, err := metadata_service.RecordActivity(tx, binding.subject, "", activityBefore)
	if err != nil {
		replicaFailure(w, err)
		return
	}
	if !binding.revalidate(w, r, true) {
		return
	}
	if err = tx.Commit(); err != nil {
		replicaFailure(w, err)
		return
	}
	notifyProjectSyncEvent(binding.path)
	metadata_service.DispatchCommittedMutation(metadata_service.CommittedMutation{
		ProjectID: r.PathValue("project"),
		ActorID:   binding.subject,
		Source:    metadata_service.MutationSourcePublish,
		Events:    activityEvents,
	})
	data, err := encodeReplica(receipt)
	if err != nil {
		replicaFailure(w, err)
		return
	}
	writeReplica(w, data)
}

func decodePublishRequest(r *http.Request) (*pb.ReplicaPublishRequest, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, replica.MaxMetadataBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request: %w", err)
	}
	if len(body) > replica.MaxMetadataBytes {
		return nil, errors.New("request exceeds limit")
	}
	raw := body
	if r.Header.Get("Content-Encoding") == "zstd" {
		raw, err = zstd.Decompress(nil, body)
		if err != nil {
			return nil, errors.New("invalid compressed payload")
		}
		if len(raw) > replica.MaxMetadataBytes {
			return nil, errors.New("decompressed request exceeds limit")
		}
	}
	req := &pb.ReplicaPublishRequest{}
	if err := proto.Unmarshal(raw, req); err != nil {
		return nil, errors.New("invalid protobuf payload")
	}
	return req, nil
}

func writePublishError(w http.ResponseWriter, err error) {
	var conflictErr *replica.PublishConflictError
	switch {
	case errors.As(err, &conflictErr):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(conflictErr.Result)
	case errors.Is(err, replica.ErrRevisionConflict):
		SendErrorResponse(w, "revision_conflict", http.StatusConflict)
	case errors.Is(err, replica.ErrOperationConflict):
		SendErrorResponse(w, "operation_conflict", http.StatusConflict)
	case errors.Is(err, replica.ErrForbidden):
		SendErrorResponse(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, replica.ErrIdentity):
		SendErrorResponse(w, "project_not_found", http.StatusNotFound)
	case errors.Is(err, replica.ErrInvalidPublish):
		SendErrorResponse(w, err.Error(), http.StatusBadRequest)
	default:
		replicaFailure(w, err)
	}
}

type replicaBinding struct {
	subject, id, path string
	open              func() (*sqlx.DB, error)
	readOnly          bool
}

func writeSnapshotError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, replica.ErrIdentity):
		SendErrorResponse(w, "project_not_found", http.StatusNotFound)
	case errors.Is(err, error_service.ErrUserNotFound):
		SendErrorResponse(w, "project_access_revoked", http.StatusForbidden)
	case errors.Is(err, error_service.ErrRoleNotFound):
		SendErrorResponse(w, "membership_inconsistent", http.StatusConflict)
	case errors.Is(err, replica.ErrInvalidSnapshot):
		SendErrorResponse(w, err.Error(), http.StatusConflict)
	default:
		replicaFailure(w, err)
	}
}

func (b replicaBinding) current(w http.ResponseWriter, r *http.Request) bool {
	return b.revalidate(w, r, false)
}

func (b replicaBinding) revalidate(w http.ResponseWriter, r *http.Request, requireWrite bool) bool {
	current, ok := resolveReplica(w, r)
	if !ok {
		return false
	}
	if current.subject != b.subject || current.id != b.id || current.path != b.path {
		SendErrorResponse(w, "project_not_found", http.StatusNotFound)
		return false
	}
	if requireWrite && current.readOnly {
		SendErrorResponse(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func replicaFailure(w http.ResponseWriter, err error) {
	log.Printf("Replica request failed: %v", err)
	SendErrorResponse(w, "replica_unavailable", http.StatusServiceUnavailable)
}

func encodeReplica(msg proto.Message) ([]byte, error) {
	if proto.Size(msg) > replica.MaxMetadataBytes {
		return nil, fmt.Errorf("replica response exceeds limit")
	}
	wire, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return zstd.Compress(nil, wire)
}

func writeReplica(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Encoding", "zstd")
	if _, err := w.Write(data); err != nil {
		log.Printf("Write replica response: %v", err)
	}
}

func resolveReplica(w http.ResponseWriter, r *http.Request) (replicaBinding, bool) {
	principal, ok := getAuthUser(r)
	if !ok {
		SendErrorResponse(w, "authentication_required", http.StatusUnauthorized)
		return replicaBinding{}, false
	}
	studioUser, member, err := getStudioUser(principal.Id)
	if err != nil {
		replicaFailure(w, err)
		return replicaBinding{}, false
	}
	if !member {
		SendErrorResponse(w, "project_access_revoked", http.StatusForbidden)
		return replicaBinding{}, false
	}
	path, err := safeProjectPath(CONFIG.ProjectsDir, r.PathValue("project"))
	if err != nil || !utils.FileExists(path) {
		SendErrorResponse(w, "project_not_found", http.StatusNotFound)
		return replicaBinding{}, false
	}
	return replicaBinding{
		subject:  principal.Id,
		path:     path,
		open:     func() (*sqlx.DB, error) { return utils.OpenDb(path) },
		readOnly: strings.EqualFold(studioUser.RoleName, "guest"),
	}, true
}

const replicaRevisionHeader = "X-Clustta-Sync-Token"

func requireReplicaMember(w http.ResponseWriter, tx *sqlx.Tx, subject string) bool {
	_, err := repository.GetUser(tx, subject)
	if err == nil {
		return true
	}
	switch {
	case errors.Is(err, error_service.ErrUserNotFound):
		SendErrorResponse(w, "project_access_revoked", http.StatusForbidden)
	case errors.Is(err, error_service.ErrRoleNotFound):
		SendErrorResponse(w, "membership_inconsistent", http.StatusConflict)
	default:
		log.Printf("Read project membership: %v", err)
		SendErrorResponse(w, "Failed to read project membership", http.StatusInternalServerError)
	}
	return false
}
