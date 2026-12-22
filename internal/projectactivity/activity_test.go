package projectactivity

import (
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func activityTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	db.MustExec(`
    CREATE TABLE config(name TEXT PRIMARY KEY,value TEXT,mtime INTEGER);
    INSERT INTO config VALUES('version','2.4',1);
    CREATE TABLE "user"(id TEXT PRIMARY KEY,first_name TEXT,last_name TEXT,username TEXT);
    INSERT INTO "user" VALUES('author','Ada','Smith','ada');
    CREATE TABLE asset(id TEXT PRIMARY KEY,name TEXT,assignee_id TEXT,trashed BOOLEAN);
    INSERT INTO asset VALUES('asset','Shot','assigned',0),('hidden','Hidden','other',0);
    CREATE TABLE asset_checkpoint(id TEXT PRIMARY KEY,created_at TEXT,author_id TEXT,asset_id TEXT,group_id TEXT,version_number INTEGER,trashed BOOLEAN);
    INSERT INTO asset_checkpoint VALUES('cp1','2026-01-01T00:00:00Z','author','asset','batch',1,1),('cp2','2026-01-02T00:00:00Z','author','hidden','batch',1,0);
    CREATE TABLE collection(id TEXT PRIMARY KEY,name TEXT,trashed BOOLEAN);
    CREATE TABLE collection_assignee(collection_id TEXT,assignee_id TEXT);
    `)
	return db
}

func TestBackfillAndActivityRead(t *testing.T) {
	db := activityTestDB(t)
	tx := db.MustBegin()
	if err := Prepare(tx, true); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(tx, true); err != nil {
		t.Fatal(err)
	}
	if err := RecordCheckpoint(tx, "cp1"); err != nil {
		t.Fatal(err)
	}
	if err := Append(tx, Event{ActorID: "actor", ActorName: "Actor", Kind: "asset.updated", TargetType: "asset", TargetID: "asset", Summary: "assigned Shot"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = db.MustBegin()
	defer tx.Rollback()
	admin := Scope{ProjectID: "project", Subject: "admin", Admin: true}
	page, err := Read(tx, admin, Query{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("admin page: %+v %v", page, err)
	}
	next, err := Read(tx, admin, Query{Limit: 2, Cursor: page.NextCursor})
	if err != nil || len(next.Items) != 2 || next.Items[1].ID != "checkpoint:cp1" || !next.Items[1].Backfilled || next.Items[1].ActorName != "Ada Smith" || next.Items[1].GroupID != "batch" || next.Items[1].CheckpointVersion != 1 {
		t.Fatalf("backfilled page: %+v %v", next, err)
	}
	groups, err := Read(tx, admin, Query{Mode: "actors"})
	if err != nil || len(groups.Groups) != 2 || groups.Groups[1].Count != 2 {
		t.Fatalf("groups: %+v %v", groups, err)
	}
	restricted := Scope{ProjectID: "project", Subject: "assigned", Assets: "[\"asset\",\"hidden\"]", Collections: "[]", Subscriptions: "[]", ViewCheckpoint: true}
	member, err := Read(tx, restricted, Query{})
	if err != nil || len(member.Items) != 2 {
		t.Fatalf("assigned activity: %+v %v", member, err)
	}
	restricted.Subscriptions = "[\"hidden\"]"
	member, err = Read(tx, restricted, Query{})
	if err != nil || len(member.Items) != 3 {
		t.Fatalf("subscribed activity: %+v %v", member, err)
	}

	restricted.ViewCheckpoint = false
	member, err = Read(tx, restricted, Query{})
	if err != nil || len(member.Items) != 1 {
		t.Fatalf("checkpoint visibility: %+v %v", member, err)
	}
	restricted.ViewCheckpoint = true
	first, err := Read(tx, restricted, Query{Limit: 1})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("restricted cursor: %+v %v", first, err)
	}
	tx.MustExec("UPDATE asset SET assignee_id='other' WHERE id='asset'")
	if _, err := Read(tx, restricted, Query{Cursor: first.NextCursor}); err != ErrCursor {
		t.Fatalf("scope check: %v", err)
	}
	tx.MustExec("DELETE FROM asset_checkpoint WHERE id='cp1'")
	if err := Prepare(tx, true); err != nil {
		t.Fatal(err)
	}
	retained, err := Read(tx, admin, Query{})
	if err != nil || len(retained.Items) != 3 {
		t.Fatalf("historical checkpoint removed: %+v %v", retained, err)
	}
	var version string
	if err := tx.Get(&version, "SELECT value FROM config WHERE name='version'"); err != nil || version != "2.4" {
		t.Fatalf("schema changed: %s %v", version, err)
	}
}

func TestActivityRollback(t *testing.T) {
	db := activityTestDB(t)
	tx := db.MustBegin()
	if err := Prepare(tx, true); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx = db.MustBegin()
	if err := Append(tx, Event{ActorID: "author", Kind: "asset.updated", TargetType: "asset", TargetID: "asset", Summary: "changed"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.Get(&count, "SELECT COUNT(*) FROM project_activity"); err != nil || count != 2 {
		t.Fatalf("rolled back activity count %d, err=%v", count, err)
	}
}
