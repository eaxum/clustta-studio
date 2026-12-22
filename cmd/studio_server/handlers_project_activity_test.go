package main

import (
	"clustta/internal/projectactivity"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectActivityClosedProjectAdmin(t *testing.T) {
	_, userID := setupOnboardingTestEnv(t)
	CONFIG.ProjectsDir = t.TempDir()
	db := checkpointCollisionFixture(t)
	db.MustExec("INSERT INTO config(name,value,mtime) VALUES('project_id','project',1),('is_closed','1',1)")
	db.MustExec("INSERT INTO role(id,mtime,name) VALUES('project-admin',1,'admin')")
	db.MustExec("INSERT INTO user(id,mtime,added_at,first_name,last_name,username,email,role_id) VALUES(?,1,1,'Admin','User','admin','admin@example.com','project-admin')", userID)
	tx := db.MustBegin()
	if err := projectactivity.Prepare(tx, true); err != nil {
		t.Fatal(err)
	}
	if err := projectactivity.Append(tx, projectactivity.Event{ActorID: userID, Kind: "asset.deleted", TargetType: "asset", TargetID: "removed", Summary: "deleted asset"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	req := withStudioUser(httptest.NewRequest(http.MethodGet, "/collision/activity", nil), UserInfo{Id: userID})
	req.SetPathValue("project", "collision")
	w := httptest.NewRecorder()
	GetProjectActivity(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("read closed activity %d: %s", w.Code, w.Body.String())
	}
	var page projectactivity.Page
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Items) != 3 || page.ProjectID != "project" {
		t.Fatalf("activity response %+v: %v", page, err)
	}
}
