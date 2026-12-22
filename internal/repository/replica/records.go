package replica

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"clustta/internal/repository/repositorypb"
	"github.com/jmoiron/sqlx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const ContractVersion = 1
const MaxMetadataBytes = 64 << 20

// Table order satisfies cross-table references. Field numbers are stable across host schemas.
type table struct {
	name  string
	field protoreflect.FieldNumber
}

var tables = []table{
	{"role", 10}, {"user", 9}, {"status", 7}, {"tag", 15}, {"collection_type", 11}, {"asset_type", 3}, {"dependency_type", 8},
	{"collection", 12}, {"collection_assignee", 13}, {"asset", 2}, {"asset_checkpoint", 4}, {"asset_tag", 16}, {"asset_checkpoint_tag", 26},
	{"asset_dependency", 5}, {"collection_dependency", 6}, {"template", 14}, {"workflow", 17}, {"workflow_collection", 19}, {"workflow_asset", 20}, {"workflow_link", 18},
	{"integration_project", 22}, {"integration_collection_mapping", 23}, {"integration_asset_mapping", 24},
}

func columnName(scope, name string) string {
	switch scope + "." + name {
	case "asset_checkpoint.author_uid":
		return "author_id"
	case "user.role", "workflow_collection.parent_id", "workflow_link.linked_workflow_name", "workflow_asset.workflow_collection_id", "collection.collection_path":
		return ""
	}
	if name == "synced" {
		return ""
	}
	return name
}

type column struct {
	field protoreflect.FieldDescriptor
	name  string
}

func columns(scope string, desc protoreflect.MessageDescriptor) []column {
	var result []column
	fields := desc.Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if name := columnName(scope, string(f.Name())); name != "" {
			result = append(result, column{f, name})
		}
	}
	return result
}

func readValue(row protoreflect.Message, col column, raw []byte) error {
	if raw == nil {
		return nil
	}
	var value protoreflect.Value
	switch col.field.Kind() {
	case protoreflect.BytesKind:
		value = protoreflect.ValueOfBytes(raw)
	case protoreflect.StringKind:
		value = protoreflect.ValueOfString(string(raw))
	case protoreflect.Int64Kind:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return err
		}
		value = protoreflect.ValueOfInt64(n)
	case protoreflect.BoolKind:
		b, err := strconv.ParseBool(string(raw))
		if err != nil {
			return err
		}
		value = protoreflect.ValueOfBool(b)
	default:
		return fmt.Errorf("unsupported replica field %s", col.field.FullName())
	}
	row.Set(col.field, value)
	return nil
}

func readTable(ctx context.Context, tx *sqlx.Tx, data *repositorypb.ProjectData, t table, predicate string, args []any, remaining *int) error {
	msg := data.ProtoReflect()
	field := msg.Descriptor().Fields().ByNumber(t.field)
	cols := columns(t.name, field.Message())
	names := make([]string, 0, len(cols))
	for _, col := range cols {
		// Cast dates to text so the sqlite driver cannot normalize stored timestamps.
		names = append(names, "CAST("+col.name+" AS BLOB)")
	}
	query := "SELECT " + strings.Join(names, ",") + " FROM " + t.name + " WHERE " + predicate + " ORDER BY id"
	rows, err := tx.QueryxContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	list := msg.Mutable(field).List()
	values := make([][]byte, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		item := list.NewElement()
		row := item.Message()
		for i, col := range cols {
			if err := readValue(row, col, values[i]); err != nil {
				return fmt.Errorf("%s.%s: %w", t.name, col.name, err)
			}
		}
		*remaining -= proto.Size(row.Interface()) + len(t.name) + len(row.Get(row.Descriptor().Fields().ByName("id")).String()) + 16
		if *remaining < 0 {
			return fmt.Errorf("replica metadata exceeds %d bytes", MaxMetadataBytes)
		}
		list.Append(item)
	}
	return rows.Err()
}

func snapshotSettings(tx *sqlx.Tx, defaults map[string][]byte) ([]*repositorypb.ReplicaSetting, error) {
	keys := []string{"project_name", "project_icon", "is_closed", "ignore_list", "project_preview", "project_script_settings", "dcc_prelaunch_hooks"}
	return readSettingsForKeys(tx, keys, defaults)
}

func readSettingsForKeys(tx *sqlx.Tx, keys []string, defaults map[string][]byte) ([]*repositorypb.ReplicaSetting, error) {
	settings := make([]*repositorypb.ReplicaSetting, 0, len(keys))
	for _, key := range keys {
		setting := &repositorypb.ReplicaSetting{Key: key}
		var value []byte
		var mtime int64
		err := tx.QueryRow("SELECT CAST(value AS BLOB),mtime FROM config WHERE name=?", key).Scan(&value, &mtime)
		switch err {
		case nil:
			setting.Value = value
			setting.Mtime = &mtime
		case sql.ErrNoRows:
			setting.Value = defaults[key]
		default:
			return nil, err
		}
		settings = append(settings, setting)
	}
	return settings, nil
}
