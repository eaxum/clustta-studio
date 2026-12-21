package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReplicaReadsUseLiveMembershipAndRevision(t *testing.T) {
	oldDirectory := CONFIG.ProjectsDir
	CONFIG.ProjectsDir = t.TempDir()
	t.Cleanup(func() { CONFIG.ProjectsDir = oldDirectory })
	db := checkpointCollisionFixture(t)
	const revision = "committed-token"
	db.MustExec("INSERT INTO config(name, value, mtime) VALUES ('sync_token', ?, 1)", revision)

	for _, endpoint := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"data", GetDataHandler},
		{"sync-token", GetProjectSyncTokenHandler},
	} {
		for _, subject := range []string{"artist", "removed"} {
			t.Run(endpoint.path+"/"+subject, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/collision/"+endpoint.path, nil)
				req.SetPathValue("project", "collision")
				req = req.WithContext(context.WithValue(req.Context(), apiUserContextKey, UserInfo{Id: subject}))
				w := httptest.NewRecorder()
				endpoint.handler(w, req)
				if subject == "removed" {
					if w.Code != http.StatusForbidden || w.Header().Get(replicaRevisionHeader) != "" {
						t.Fatalf("nonmember response %d, headers %v", w.Code, w.Header())
					}
					return
				}
				if w.Code != http.StatusOK {
					t.Fatalf("member response %d: %s", w.Code, w.Body.String())
				}
				got := w.Header().Get(replicaRevisionHeader)
				if endpoint.path == "sync-token" {
					got = w.Body.String()
				}
				if got != revision {
					t.Fatalf("got revision %q, want %q", got, revision)
				}
			})
		}
	}
}
