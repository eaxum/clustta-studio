package migrations

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const ChangelogTableSQL = `
CREATE TABLE IF NOT EXISTS project_changelog (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    table_name TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    op TEXT NOT NULL,
    mtime INTEGER NOT NULL DEFAULT 0
);`

var changelogSyncTables = []string{
	"role", "user", "status", "tag", "collection_type", "asset_type", "dependency_type",
	"collection", "collection_assignee", "asset", "asset_checkpoint", "asset_tag", "asset_checkpoint_tag",
	"asset_dependency", "collection_dependency", "template", "workflow", "workflow_collection", "workflow_asset", "workflow_link",
	"integration_project", "integration_collection_mapping", "integration_asset_mapping",
}

const changelogConfigKeysSQL = `'project_name','project_icon','is_closed','ignore_list','project_preview','project_script_settings','dcc_prelaunch_hooks'`

// EnsureChangelogSchema idempotently creates the project_changelog table,
// initializes generation/retention config keys, and installs row triggers.
func EnsureChangelogSchema(tx *sqlx.Tx) error {
	if _, err := tx.Exec(ChangelogTableSQL); err != nil {
		return err
	}
	var hasConfig int
	if err := tx.Get(&hasConfig, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'config'"); err != nil {
		return err
	}
	if hasConfig > 0 {
		if _, err := tx.Exec(
			"INSERT OR IGNORE INTO config (name, value, mtime) VALUES ('changelog_generation', ?, 0)",
			uuid.New().String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"INSERT OR IGNORE INTO config (name, value, mtime) VALUES ('changelog_min_seq', '0', 0)",
		); err != nil {
			return err
		}
		if err := installConfigChangelogTriggers(tx); err != nil {
			return err
		}
	}
	var hasTomb int
	if err := tx.Get(&hasTomb, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'tomb'"); err != nil {
		return err
	}
	for _, table := range changelogSyncTables {
		var exists int
		if err := tx.Get(&exists, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table); err != nil {
			return err
		}
		if exists == 0 {
			continue
		}
		if err := installTableChangelogTriggers(tx, table); err != nil {
			return err
		}
		if hasTomb > 0 {
			if _, err := tx.Exec(
				fmt.Sprintf("DELETE FROM tomb WHERE lower(table_name) = ? AND id IN (SELECT id FROM %s)", table),
				table,
			); err != nil {
				return err
			}
			if table == "user" {
				if _, err := tx.Exec(
					"CREATE TRIGGER IF NOT EXISTS user_insert_clear_tomb AFTER INSERT ON user FOR EACH ROW BEGIN DELETE FROM tomb WHERE id = NEW.id AND lower(table_name) = 'user'; END",
				); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ResetChangelogGeneration assigns a new generation UUID when restoring or resetting
// a project database so previously issued cursors fall back to a fresh snapshot.
func ResetChangelogGeneration(tx *sqlx.Tx) error {
	_, err := tx.Exec(
		`INSERT INTO config (name, value, mtime) VALUES ('changelog_generation', ?, 0)
		 ON CONFLICT(name) DO UPDATE SET value = excluded.value`,
		uuid.New().String(),
	)
	return err
}

func installTableChangelogTriggers(tx *sqlx.Tx, table string) error {
	stmts := []string{
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_%s_insert AFTER INSERT ON %s FOR EACH ROW BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('%s', NEW.id, 'insert', NEW.mtime); END",
			table, table, table,
		),
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_%s_update AFTER UPDATE ON %s FOR EACH ROW BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('%s', NEW.id, 'update', NEW.mtime); END",
			table, table, table,
		),
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_%s_delete AFTER DELETE ON %s FOR EACH ROW BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('%s', OLD.id, 'delete', OLD.mtime); END",
			table, table, table,
		),
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func installConfigChangelogTriggers(tx *sqlx.Tx) error {
	stmts := []string{
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_config_insert AFTER INSERT ON config FOR EACH ROW WHEN lower(NEW.name) IN (%s) BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('config', lower(NEW.name), 'insert', NEW.mtime); END",
			changelogConfigKeysSQL,
		),
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_config_update AFTER UPDATE ON config FOR EACH ROW WHEN lower(NEW.name) IN (%s) BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('config', lower(NEW.name), 'update', NEW.mtime); END",
			changelogConfigKeysSQL,
		),
		fmt.Sprintf(
			"CREATE TRIGGER IF NOT EXISTS changelog_config_delete AFTER DELETE ON config FOR EACH ROW WHEN lower(OLD.name) IN (%s) BEGIN INSERT INTO project_changelog (table_name, entity_id, op, mtime) VALUES ('config', lower(OLD.name), 'delete', OLD.mtime); END",
			changelogConfigKeysSQL,
		),
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
