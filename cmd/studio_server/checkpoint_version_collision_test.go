package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clustta/internal/compatibility"
	"clustta/internal/constants"
	"clustta/internal/repository"
	"clustta/internal/repository/repositorypb"

	"github.com/DataDog/zstd"
	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
)

func checkpointCollisionFixture(t *testing.T) *sqlx.DB {
	t.Helper()
	db := sqlx.MustOpen("sqlite3", filepath.Join(CONFIG.ProjectsDir, "collision.clst"))
	t.Cleanup(func() { db.Close() })
	db.MustExec(repository.ProjectSchema)
	db.MustExec("INSERT INTO config (name, value, mtime) VALUES ('working_dir', ?, 1)", CONFIG.ProjectsDir)
	db.MustExec(`
		INSERT INTO role (id, mtime, name, view_asset, create_checkpoint, pull_chunk, project_wide_scope)
		VALUES ('artist-role', 1, 'artist', 1, 1, 1, 1);
		INSERT INTO user (id, mtime, added_at, first_name, last_name, username, email, role_id)
		VALUES ('artist', 1, 1, 'Test', 'Artist', 'artist', 'artist@example.com', 'artist-role');
		INSERT INTO status (id, mtime, name, short_name) VALUES ('status', 1, 'Ready', 'ready');
		INSERT INTO asset_type (id, mtime, name, icon) VALUES ('type', 1, 'Generic', 'generic');
		INSERT INTO chunk (hash, data, size) VALUES ('chunk1', x'00', 1);
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id)
		VALUES ('boy', 1, 1, 'Boy', '.blend', 'status', 'type');
		INSERT INTO asset_checkpoint (id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id, version_number)
		VALUES ('boy-v1', 1, 1, 'boy', 'hash1', 1, 0, '', 'artist', 1), ('boy-v2', 2, 2, 'boy', 'hash2', 2, 0, '', 'artist', 2);
	`)
	return db
}

func pushCheckpoints(t *testing.T, checkpoints ...*repositorypb.Checkpoint) *httptest.ResponseRecorder {
	t.Helper()
	data := &repositorypb.ProjectData{AssetsCheckpoints: checkpoints}
	payload, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := zstd.CompressLevel(nil, payload, 3)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/project/collision/data", bytes.NewReader(compressed))
	request.SetPathValue("project", "collision")
	request = request.WithContext(context.WithValue(request.Context(), apiUserContextKey, UserInfo{Id: "artist"}))
	request = request.WithContext(compatibility.WithAPIContext(request.Context(), compatibility.APIContext{Version: compatibility.CurrentAPIVersion}))
	response := httptest.NewRecorder()
	PostDataHandler(response, request)
	return response
}

func pullProjectData(t *testing.T) *repositorypb.ProjectData {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/project/collision/data", strings.NewReader(`{"user_id":"artist"}`))
	request.SetPathValue("project", "collision")
	request = request.WithContext(context.WithValue(request.Context(), apiUserContextKey, UserInfo{Id: "artist"}))
	request = request.WithContext(compatibility.WithAPIContext(request.Context(), compatibility.APIContext{Version: compatibility.CurrentAPIVersion}))
	response := httptest.NewRecorder()
	GetDataHandler(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("pull: %d %s", response.Code, response.Body.String())
	}
	decoded, err := zstd.Decompress(nil, response.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var data repositorypb.ProjectData
	if err := proto.Unmarshal(decoded, &data); err != nil {
		t.Fatal(err)
	}
	return &data
}

func offlineCheckpoint(id string, version int64, createdAtEpoch int64) *repositorypb.Checkpoint {
	return &repositorypb.Checkpoint{
		Id:             id,
		AssetId:        "boy",
		Mtime:          10,
		CreatedAt:      time.Unix(createdAtEpoch, 0).UTC().Format(time.RFC3339),
		XxhashChecksum: "hash-" + id,
		TimeModified:   1,
		FileSize:       1,
		Chunks:         "chunk1",
		AuthorUid:      "artist",
		GroupId:        "group",
		VersionNumber:  version,
	}
}

// TestCheckpointVersionCollisionEndToEnd pushes two offline-created checkpoints
// that both carry the provisional number 3 through the production data handler
// and verifies the studio assigns distinct immutable numbers, the pull payload
// carries them, and a replica write converges the client's provisional number.
func TestCheckpointVersionCollisionEndToEnd(t *testing.T) {
	oldDirectory, oldPrivate := CONFIG.ProjectsDir, constants.PrivateMode
	CONFIG.ProjectsDir = t.TempDir()
	constants.PrivateMode = false
	defer func() {
		CONFIG.ProjectsDir, constants.PrivateMode = oldDirectory, oldPrivate
	}()
	db := checkpointCollisionFixture(t)

	response := pushCheckpoints(t, offlineCheckpoint("client-a-checkpoint", 3, 100))
	if response.Code != http.StatusOK {
		t.Fatalf("first push: %d %s", response.Code, response.Body.String())
	}
	response = pushCheckpoints(t, offlineCheckpoint("client-b-checkpoint", 3, 200))
	if response.Code != http.StatusOK {
		t.Fatalf("second push: %d %s", response.Code, response.Body.String())
	}

	versions := map[string]int64{}
	rows, err := db.Query("SELECT id, version_number FROM asset_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var version int64
		if err := rows.Scan(&id, &version); err != nil {
			t.Fatal(err)
		}
		versions[id] = version
	}
	rows.Close()
	if versions["boy-v1"] != 1 || versions["boy-v2"] != 2 {
		t.Fatalf("existing numbers mutated: %v", versions)
	}
	a, b := versions["client-a-checkpoint"], versions["client-b-checkpoint"]
	if a == b || a < 3 || b < 3 || a > 4 || b > 4 {
		t.Fatalf("expected distinct numbers 3 and 4, got %d and %d", a, b)
	}

	pulled := pullProjectData(t)
	pulledVersions := map[string]int64{}
	for _, checkpoint := range pulled.AssetsCheckpoints {
		pulledVersions[checkpoint.Id] = checkpoint.VersionNumber
	}
	if pulledVersions["client-a-checkpoint"] != a || pulledVersions["client-b-checkpoint"] != b {
		t.Fatalf("pull payload lost assigned numbers: %v", pulledVersions)
	}

	// Replica convergence: client B still has its provisional 3 locally.
	clientDB := sqlx.MustOpen("sqlite3", filepath.Join(t.TempDir(), "client.clst"))
	defer clientDB.Close()
	clientDB.MustExec(repository.ProjectSchema)
	clientDB.MustExec(`
		INSERT INTO asset (id, created_at, mtime, name, extension, status_id, asset_type_id)
		VALUES ('boy', 1, 1, 'Boy', '.blend', 'status', 'type');
		INSERT INTO asset_checkpoint (id, created_at, mtime, asset_id, xxhash_checksum, time_modified, file_size, chunks, author_id, version_number)
		VALUES ('client-b-checkpoint', 200, 10, 'boy', 'hash-client-b-checkpoint', 1, 1, '[]', 'artist', 3);
	`)
	tx, err := clientDB.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := repository.SaveCheckpoints(tx, repository.FromPbCheckpoints(pulled.AssetsCheckpoints), false); err != nil {
		t.Fatal(err)
	}
	converged := map[string]int64{}
	clientRows, err := tx.Query("SELECT id, version_number FROM asset_checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	for clientRows.Next() {
		var id string
		var version int64
		if err := clientRows.Scan(&id, &version); err != nil {
			t.Fatal(err)
		}
		converged[id] = version
	}
	clientRows.Close()
	if converged["client-b-checkpoint"] != b {
		t.Fatalf("replica kept provisional number: %v", converged)
	}
	if converged["client-a-checkpoint"] != a {
		t.Fatalf("replica missing other client's checkpoint: %v", converged)
	}
}
